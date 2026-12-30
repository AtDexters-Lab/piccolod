package network

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"piccolod/internal/network/nmclient"
)

const (
	lanPort      = dbus.ObjectPath("/org/freedesktop/NetworkManager/Devices/2")
	secondPort   = dbus.ObjectPath("/org/freedesktop/NetworkManager/Devices/3")
	wirelessPort = dbus.ObjectPath("/org/freedesktop/NetworkManager/Devices/4")
)

// lostRoutesConn is the fault that kept a server offline on Dec 29, 2026, as
// NetworkManager 1.46 and 1.54 show it in a test network. Another device has
// claimed the address after it was accepted: still activated, address still
// there, routes gone.
func lostRoutesConn() *nmclient.ActiveConnectionInfo {
	return &nmclient.ActiveConnectionInfo{
		Path:           "/org/freedesktop/NetworkManager/ActiveConnection/7",
		ID:             "Wired connection 1",
		State:          uint32(nmclient.NMActiveConnectionStateActivated),
		IP4Address:     "192.0.2.37",
		IP4Addresses:   []string{"192.0.2.37"},
		IP4RoutesKnown: true,

		IP4NoSubnetRoute: true,
	}
}

// leaseEndedConn is the same port some hours later. NetworkManager has renewed
// the lease in time, but the address went with the old one.
func leaseEndedConn() *nmclient.ActiveConnectionInfo {
	c := lostRoutesConn()
	c.IP4Address, c.IP4Addresses, c.IP4Leased = "", nil, true
	return c
}

func hotspotConn() *nmclient.ActiveConnectionInfo {
	return &nmclient.ActiveConnectionInfo{
		ID:             nmclient.HotspotIDPrefix + "setup",
		State:          uint32(nmclient.NMActiveConnectionStateActivated),
		IP4Address:     "10.42.0.1",
		IP4Addresses:   []string{"10.42.0.1"},
		IP4RoutesKnown: true,

		IP4NoSubnetRoute: true,
	}
}

type recordingAP struct{ active bool }

func (a *recordingAP) Enter(context.Context) error { a.active = true; return nil }
func (a *recordingAP) Exit(context.Context) error  { a.active = false; return nil }
func (a *recordingAP) Active() bool                { return a.active }
func (a *recordingAP) SSID() string                { return "setup" }

type recordingSystem struct{ reboots int }

func (r *recordingSystem) Reboot(context.Context, string) error { r.reboots++; return nil }

// callArgs lists the arguments of all calls to one method, in order.
func callArgs(nm *nmclient.StubClient, method string) []any {
	var args []any
	for _, call := range nm.Calls {
		if call.Method == method {
			args = append(args, call.Args...)
		}
	}
	return args
}

// The whole path from observation to repair: third check in a row, one
// reconnect for each port that has the fault, and nothing else.
func TestLostRoutes_SupervisorReconnectsThePort(t *testing.T) {
	cable := func(path dbus.ObjectPath, iface string, connected bool) nmclient.EthernetDevice {
		d := nmclient.EthernetDevice{Path: path, Interface: iface, Carrier: connected, State: nmclient.NMDeviceStateUnavailable}
		if connected {
			d.State = nmclient.NMDeviceStateActivated
		}
		return d
	}
	cases := []struct {
		name    string
		eth     []nmclient.EthernetDevice
		conns   map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo
		hotspot bool
		want    []dbus.ObjectPath
	}{
		{"cable, setup hotspot open", []nmclient.EthernetDevice{cable(lanPort, "enp1s0", true)},
			map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo{lanPort: lostRoutesConn(), wirelessPort: hotspotConn()}, true, []dbus.ObjectPath{lanPort}},
		{"cable in the second port", []nmclient.EthernetDevice{cable(lanPort, "enp1s0", false), cable(secondPort, "enp2s0", true)},
			map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo{secondPort: lostRoutesConn(), wirelessPort: hotspotConn()}, true, []dbus.ObjectPath{secondPort}},
		{"both cable ports", []nmclient.EthernetDevice{cable(lanPort, "enp1s0", true), cable(secondPort, "enp2s0", true)},
			map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo{lanPort: lostRoutesConn(), secondPort: lostRoutesConn(), wirelessPort: hotspotConn()}, true, []dbus.ObjectPath{lanPort, secondPort}},
		{"cable, address gone with the lease", []nmclient.EthernetDevice{cable(lanPort, "enp1s0", true)},
			map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo{lanPort: leaseEndedConn(), wirelessPort: hotspotConn()}, true, []dbus.ObjectPath{lanPort}},
		{"Wi-Fi", nil,
			map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo{wirelessPort: lostRoutesConn()}, false, []dbus.ObjectPath{wirelessPort}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.tcpL3Up = false
			f.nm.EthernetDevicesResult = tc.eth
			f.nm.WiFiDevicesResult = []nmclient.WiFiDevice{{Path: wirelessPort, Interface: "wlan0", State: nmclient.NMDeviceStateActivated}}
			f.nm.ActiveConnByDevice = tc.conns
			// A port that refuses must not keep the next one from its turn.
			f.nm.ReconnectErr = errors.New("refused")

			dir := t.TempDir()
			led := NewLedgerStoreWithPaths(dir+"/persistent.json", dir+"/volatile.json", dir+"/legacy")
			led.Load()
			s := NewSupervisor(f.prober, led, NewStaticSystemState(false, ""))
			apAct, sysAct := &recordingAP{active: tc.hotspot}, &recordingSystem{}
			firstPort := func(DeviceKind) dbus.ObjectPath { return lanPort }
			s.SetActuators(NewDeviceActuator(f.nm, f.run, firstPort, nil, apAct.Active), apAct, sysAct)
			s.EnableActuation(true)

			for i := 0; i < NofM-1; i++ {
				s.runTick(context.Background())
			}
			if got := led.Snapshot().LastBounceAt; len(got) != 0 {
				t.Fatalf("reconnected before %d checks in a row: %v", NofM, got)
			}
			for i := 0; i < 5; i++ {
				s.runTick(context.Background())
			}
			deadline := time.Now().Add(2 * time.Second)
			for f.nm.CallCount("Reconnect") < len(tc.want) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			var want []any
			for _, port := range tc.want {
				want = append(want, lostRoutesConn().Path, port)
			}
			if got := callArgs(f.nm, "Reconnect"); !slices.Equal(got, want) {
				t.Errorf("reconnects within the quiet period = %v, want %v", got, want)
			}
			if sysAct.reboots != 0 || f.nm.CallCount("SetWirelessEnabled") != 0 {
				t.Error("lost routes must not reboot the server or switch the radio")
			}
			if apAct.active != tc.hotspot {
				t.Error("lost routes must not change the setup hotspot")
			}
		})
	}
}

// With the internet already down, the routes must be missing on three checks in
// a row. NetworkManager rewriting them must not set it off.
func TestLostRoutes_NeedsThreeChecksInARow(t *testing.T) {
	f := newFixture(t)
	f.tcpL3Up = false
	f.nm.EthernetDevicesResult = []nmclient.EthernetDevice{{Path: lanPort, Interface: "enp1s0", Carrier: true, State: nmclient.NMDeviceStateActivated}}
	conn := lostRoutesConn()
	f.nm.ActiveConnByDevice = map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo{lanPort: conn}

	for i, step := range []struct{ missing, want bool }{
		{false, false}, {false, false}, {false, false},
		{true, false}, {true, false}, {false, false},
		{true, false}, {true, false}, {true, true}, {true, true}, {false, false},
	} {
		conn.IP4NoSubnetRoute = step.missing
		if got := f.probeN(1).Devices[DeviceEthernet].LostRoutes; (len(got) == 1) != step.want {
			t.Fatalf("check %d: lost routes = %+v, want them reported: %v", i+1, got, step.want)
		}
	}
}

// Ports that look similar must be left alone.
func TestLostRoutes_LeavesOtherPortsAlone(t *testing.T) {
	cases := []struct {
		name string
		l3Up bool
		edit func(*nmclient.ActiveConnectionInfo)
	}{
		{"another uplink works", true, func(*nmclient.ActiveConnectionInfo) {}},
		{"internet down, routes in place", false, func(c *nmclient.ActiveConnectionInfo) {
			c.IP4NoSubnetRoute, c.IP4HasDefaultRoute = false, true
		}},
		{"kept off the internet, or no router", false, func(c *nmclient.ActiveConnectionInfo) { c.IP4NoSubnetRoute = false }},
		{"no address and no lease", false, func(c *nmclient.ActiveConnectionInfo) { c.IP4Address, c.IP4Addresses = "", nil }},
		{"still connecting", false, func(c *nmclient.ActiveConnectionInfo) {
			c.State = uint32(nmclient.NMActiveConnectionStateActivating)
		}},
		{"setup hotspot", false, func(c *nmclient.ActiveConnectionInfo) { c.ID = nmclient.HotspotIDPrefix + "setup" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.tcpL3Up = tc.l3Up
			f.nm.EthernetDevicesResult = []nmclient.EthernetDevice{{Path: lanPort, Interface: "enp1s0", Carrier: true, State: nmclient.NMDeviceStateActivated}}
			conn := lostRoutesConn()
			tc.edit(conn)
			f.nm.ActiveConnByDevice = map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo{lanPort: conn}

			tick := f.probeN(2 * NofM)
			got := decideHW(tick.Devices[DeviceEthernet], emptyLedger(), tick, DeviceEthernet)
			if _, ok := got.(HWWait); !ok {
				t.Errorf("got %+v, want no action", got)
			}
		})
	}
}

// A fault that comes back is retried every 20 minutes, day after day, and never
// escalates.
func TestLostRoutes_RetriesEvenlyAndNeverReboots(t *testing.T) {
	f := newFixture(t)
	f.tcpL3Up = false
	f.nm.EthernetDevicesResult = []nmclient.EthernetDevice{{Path: lanPort, Interface: "enp1s0", Carrier: true, State: nmclient.NMDeviceStateActivated}}
	f.nm.ActiveConnByDevice = map[dbus.ObjectPath]*nmclient.ActiveConnectionInfo{lanPort: lostRoutesConn()}
	dir := t.TempDir()
	led := NewLedgerStoreWithPaths(dir+"/persistent.json", dir+"/volatile.json", dir+"/legacy")
	led.Load()

	var reconnects []time.Time
	for at := f.now; at.Before(f.now.Add(24 * time.Hour)); at = at.Add(TickInterval) {
		led.Prune(at)
		tick := f.prober.Probe(context.Background(), led.Snapshot(), at)
		switch a := decideHW(tick.Devices[DeviceEthernet], led.Snapshot(), tick, DeviceEthernet).(type) {
		case HWReconnect:
			led.RecordReconnect(a.Device, at)
			reconnects = append(reconnects, at)
		case HWBounce, HWReboot:
			t.Fatalf("%s: got %+v, want only reconnects", at, a)
		}
	}
	if len(reconnects) != 3*24 {
		t.Errorf("%d reconnects in a day, want 72", len(reconnects))
	}
	for i := 1; i < len(reconnects); i++ {
		if gap := reconnects[i].Sub(reconnects[i-1]); gap != 20*time.Minute {
			t.Fatalf("reconnects %s apart, want 20 minutes", gap)
		}
	}
}

// piccolod can restart without a reboot, after a crash for instance. That must
// not cause extra tries.
func TestLedger_ReconnectSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *LedgerStore {
		s := NewLedgerStoreWithPaths(dir+"/persistent.json", dir+"/volatile.json", dir+"/legacy")
		s.Load()
		return s
	}
	at := time.Now().Truncate(time.Second)
	open().RecordReconnect(DeviceEthernet, at)

	led := open().Snapshot()
	if !led.LastBounceAt[DeviceEthernet].Equal(at) {
		t.Errorf("last repair after a restart = %v, want %v", led.LastBounceAt[DeviceEthernet], at)
	}
	if len(led.Bounces[DeviceEthernet]) != 0 {
		t.Error("a reconnect must not use a bounce slot, because a full bounce budget leads to a reboot")
	}
}

// Some seconds pass between the check and the repair. Whatever the port does by
// then is not to be disturbed.
func TestDeviceActuator_ReconnectLooksAgainFirst(t *testing.T) {
	healed := lostRoutesConn()
	healed.IP4NoSubnetRoute = false
	joining := lostRoutesConn()
	joining.State = uint32(nmclient.NMActiveConnectionStateActivating)
	cases := []struct {
		name string
		conn *nmclient.ActiveConnectionInfo
		err  error
		want int
	}{
		{"still broken", lostRoutesConn(), nil, 1},
		{"routes are back", healed, nil, 0},
		{"owner is joining another network", joining, nil, 0},
		{"setup hotspot took the radio", hotspotConn(), nil, 0},
		{"disconnected by now", nil, nil, 0},
		{"cannot be read", nil, errors.New("no reply"), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nm := nmclient.NewStubClient()
			nm.ActiveConnResult, nm.ActiveConnErr = tc.conn, tc.err
			act := NewDeviceActuator(nm, newStubRunner(), nil, nil, nil)
			err := act.Reconnect(DeviceWiFi, PortRef{Iface: "wlan0", Path: wirelessPort})
			if (err != nil) != (tc.err != nil) {
				t.Errorf("err = %v, want %v", err, tc.err)
			}
			if n := nm.CallCount("Reconnect"); n != tc.want {
				t.Errorf("%d reconnects, want %d", n, tc.want)
			}
		})
	}
}

// Taking the port back is the step that counts: a failed release does not stop
// it, and only its own failure is reported.
func TestDeviceActuator_EthernetBounceTakesThePortBack(t *testing.T) {
	for _, fail := range []error{nil, errors.New("refused")} {
		nm := nmclient.NewStubClient()
		nm.SetManagedErr = fail
		act := NewDeviceActuator(nm, newStubRunner(),
			func(DeviceKind) dbus.ObjectPath { return lanPort }, func(DeviceKind) string { return "enp1s0" }, nil)
		if err := act.Bounce(context.Background(), DeviceEthernet); !errors.Is(err, fail) {
			t.Errorf("err = %v, want %v", err, fail)
		}
		if got, want := callArgs(nm, "SetManaged"), []any{lanPort, false, lanPort, true}; !slices.Equal(got, want) {
			t.Errorf("calls = %v, want %v", got, want)
		}
	}
}
