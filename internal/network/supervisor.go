package network

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"

	"piccolod/internal/events"
	"piccolod/internal/network/ap"
	"piccolod/internal/network/nmclient"
	"piccolod/internal/resources/pressure"
	"piccolod/internal/runner"
)

// Supervisor coordinates the per-tick probe → decide → act → snapshot
// pipeline. Implements supervisor.Component (Name/Start/Stop) and the
// public Snapshot/SetForceAP/SetSuppressAP/RequestProbeAndDecide API.
type Supervisor struct {
	prober *Prober
	led    *LedgerStore
	sys    SystemState

	devAct DeviceActuator
	apAct  APModeActuator
	sysAct SystemActuator

	bus *events.Bus

	// Lifecycle.
	mu        sync.Mutex
	stopOnce  sync.Once
	cancelCtx context.CancelFunc
	doneCh    chan struct{}
	closer    interface{ Close() error }

	// User intent — boot-volatile (N4-S4); both default false on every start.
	intentMu sync.RWMutex
	intent   UserIntent

	// Atomic-swap snapshot pointer. Snapshot() readers see whole-snapshot
	// consistency.
	snap atomic.Pointer[Snapshot]

	transition *networkTransitionStore

	// Early-tick request channel; size 1, drop-if-pending.
	requestCh chan struct{}

	// Latest tick for current status and recovery consumers.
	tickPtr atomic.Pointer[Tick]

	// Whether actuators are wired (Stage 4+ flips this to true). When false,
	// the orchestrator only probes + classifies; decisions are computed but
	// no side effects fire. Stage-1/2 testing path.
	enableActuation bool
}

// NewSupervisor constructs a probe-only supervisor. Use SetActuators to
// wire actuators and EnableActuation to start them firing.
func NewSupervisor(prober *Prober, led *LedgerStore, sys SystemState) *Supervisor {
	return &Supervisor{
		prober:     prober,
		led:        led,
		sys:        sys,
		transition: newNetworkTransitionStore(),
		doneCh:     make(chan struct{}),
		requestCh:  make(chan struct{}, 1),
	}
}

// SetActuators wires the side-effecting actuators. Call before Start.
func (s *Supervisor) SetActuators(dev DeviceActuator, apA APModeActuator, sysA SystemActuator) {
	s.devAct = dev
	s.apAct = apA
	s.sysAct = sysA
}

// SetEventBus sets the optional event bus used for typed topology and signal
// notifications.
func (s *Supervisor) SetEventBus(bus *events.Bus) { s.bus = bus }

// EnableActuation flips the supervisor from observer-only to active. Once
// true, decisions fire actuators. Stage-4 cutover toggles this.
func (s *Supervisor) EnableActuation(enable bool) { s.enableActuation = enable }

// Name implements supervisor.Component.
func (s *Supervisor) Name() string { return "network-supervisor" }

// Start implements supervisor.Component. Loads the ledger, starts the
// signal-subscription goroutines, and launches the tick loop.
func (s *Supervisor) Start(ctx context.Context) error {
	return s.start(ctx, true)
}

// StartRecovery runs and joins the first probe/decision pass before launching
// the steady-state loop. This keeps task-recovery owner reacquisition serial
// and prevents the server from declaring its bounded recovery pass complete
// while the initial network probe is still pending.
func (s *Supervisor) StartRecovery(ctx context.Context) error {
	return s.start(ctx, false)
}

func (s *Supervisor) start(ctx context.Context, runInitialInLoop bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancelCtx != nil {
		return fmt.Errorf("network-supervisor: already started")
	}

	led := s.led.Load()
	s.led.Prune(time.Now())
	log.Printf("INFO: net-supervisor: ledger loaded — reboots=%d bounces=%v actuation=%v",
		len(led.Reboots), summarizeBounces(led.Bounces), s.enableActuation)

	runCtx, cancel := context.WithCancel(pressure.WithWorkClass(ctx, pressure.WorkNetworkProbe))
	s.cancelCtx = cancel
	s.prober.Run(runCtx)

	if !runInitialInLoop {
		s.runTick(runCtx)
	}
	go s.tickLoop(runCtx, runInitialInLoop)
	return nil
}

// Stop implements supervisor.Component. Safe to call before Start: cancel
// is nil and tickLoop never runs, so we skip the doneCh wait.
func (s *Supervisor) Stop(_ context.Context) error {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		cancel := s.cancelCtx
		s.mu.Unlock()
		if cancel == nil {
			// Start was never called — nothing to wait on.
			s.prober.Stop()
			if s.closer != nil {
				_ = s.closer.Close()
			}
			return
		}
		cancel()
		s.prober.Stop()
		<-s.doneCh
		if s.closer != nil {
			_ = s.closer.Close()
		}
	})
	return nil
}

// Snapshot returns the latest published snapshot. O(1) atomic read. Returns
// the zero Snapshot if no tick has run yet.
func (s *Supervisor) Snapshot() Snapshot {
	if p := s.snap.Load(); p != nil {
		return *p
	}
	return Snapshot{}
}

// LastTick returns the most recent complete probe observation.
func (s *Supervisor) LastTick() Tick {
	if p := s.tickPtr.Load(); p != nil {
		return *p
	}
	return Tick{}
}

// SetForceAP sets the boot-volatile ForceAP intent. Effects observable on
// the next tick boundary; callers may invoke RequestProbeAndDecide to
// hasten a tick.
func (s *Supervisor) SetForceAP(v bool) {
	s.intentMu.Lock()
	s.intent.ForceAP = v
	s.intentMu.Unlock()
}

// SetSuppressAP sets the boot-volatile SuppressAP intent.
func (s *Supervisor) SetSuppressAP(v bool) {
	s.intentMu.Lock()
	s.intent.SuppressAP = v
	s.intentMu.Unlock()
}

// IntentSnapshot returns a copy of the current intent.
func (s *Supervisor) IntentSnapshot() UserIntent {
	s.intentMu.RLock()
	defer s.intentMu.RUnlock()
	return s.intent
}

// RecordExternalAPExit records an AP-toggle Exit event in the ledger. Used
// by callers that drive ap.Manager.Stop directly (e.g., the captive-portal
// connect flow tears down AP synchronously before invoking nmclient.Connect
// because the single radio cannot do AP+STA simultaneously). Without this
// call, the rate-shaper undercounts toggles and a flapping captive-portal
// failure cycle would not engage the entry budget.
func (s *Supervisor) RecordExternalAPExit(reason string) {
	s.led.RecordAPToggle(false, time.Now(), reason)
}

// RequestProbeAndDecide asks the orchestrator to run an early tick. Buffered
// channel size 1 — callers are non-blocking; if a request is already pending
// it is coalesced (drop semantics). N4-S2: dropped requests do not lose
// intent state because the next tick reads intent unconditionally.
func (s *Supervisor) RequestProbeAndDecide() {
	select {
	case s.requestCh <- struct{}{}:
	default:
	}
}

// tickLoop runs the main tick loop. Tick at 30s steady, plus opportunistic
// early ticks via RequestProbeAndDecide.
func (s *Supervisor) tickLoop(ctx context.Context, runInitial bool) {
	defer close(s.doneCh)

	// First tick fires immediately so we have a snapshot before 30s elapses.
	if runInitial {
		s.runTick(ctx)
	}

	tk := time.NewTicker(TickInterval)
	defer tk.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			s.runTick(ctx)
		case <-s.requestCh:
			// Drain any racing requests (coalesce).
			select {
			case <-s.requestCh:
			default:
			}
			s.runTick(ctx)
			// Reset the ticker so we don't immediately re-tick after the
			// requested run.
			tk.Reset(TickInterval)
		}
	}
}

// runTick performs one full pipeline pass.
func (s *Supervisor) runTick(ctx context.Context) {
	now := time.Now()
	s.led.Prune(now)
	led := s.led.Snapshot()
	tick := s.prober.Probe(ctx, led, now)
	s.tickPtr.Store(&tick)

	intent := s.IntentSnapshot()
	apActive := s.isAPActive()

	hwWiFi := decideHW(tick.Devices[DeviceWiFi], led, tick, DeviceWiFi)
	hwEth := decideHW(tick.Devices[DeviceEthernet], led, tick, DeviceEthernet)
	apA := decideAP(tick, led, intent, apActive)

	// Step 4a: synchronous ledger writes for actions about to fire. Snapshot
	// must reflect these so quiet-period gates and budget views are
	// consistent across the same tick (RFC §"Snapshot construction order").
	// rebootPersisted gates the actuator dispatch in step 4b — if the
	// reboot timestamp could not be persisted, we MUST NOT issue the
	// reboot, otherwise the next boot reads a stale ledger and the same
	// fault can immediately fire another reboot (loop).
	rebootPersisted := s.recordIntent(now, hwWiFi, hwEth, apA)

	// Step 4b: spawn actuator goroutines (async; outcomes observed next tick).
	if s.enableActuation {
		s.act(ctx, now, hwWiFi, hwEth, apA, rebootPersisted)
	}

	// Step 5: construct + publish snapshot. Only LastBounceAt is needed
	// from the post-action ledger — avoid the full clone.
	apSSID := ""
	if s.apAct != nil {
		apSSID = s.apAct.SSID()
	}
	apReason := apReasonFor(apA, intent, apActive)
	snap := buildSnapshot(tick, s.led.LastBounceAtSnapshot(), s.isAPActive(), apSSID, apReason)
	s.snap.Store(&snap)

	// Step 6: record and publish the typed network transition.
	s.recordNetworkTransition(tick, snap)

	logTick(tick, hwWiFi, hwEth, apA)
}

// recordIntent writes ledger entries synchronously for the actions about to
// fire. F-B2: writes happen on initiation, not completion.
//
// Returns rebootPersisted=true iff a Reboot was decided AND the persistent
// ledger write succeeded. Caller MUST gate the actuator dispatch on this:
// firing a reboot whose timestamp was not persisted creates a reboot loop
// (next boot reads a stale ledger and the same fault re-fires immediately).
// Bounces and AP toggles are best-effort; their persist failures only lose
// rate-shaping precision, not safety.
func (s *Supervisor) recordIntent(now time.Time, hwW, hwE HWAction, apA APAction) (rebootPersisted bool) {
	// Bounces and reconnects: each device is independent → record both arms.
	for _, a := range []HWAction{hwW, hwE} {
		switch act := a.(type) {
		case HWBounce:
			s.led.RecordBounce(act.Device, now)
		case HWReconnect:
			s.led.RecordReconnect(act.Device, now)
		}
	}

	// Reboot: at most ONE per tick. Even if both arms decided HWReboot
	// (rare; typical case is wifi OR eth Faulted), act() only fires one
	// systemctl reboot — recording two timestamps would over-count the
	// 1/2h budget and falsely starve future legitimate reboots.
	if _, ok := hwW.(HWReboot); ok {
		rebootPersisted = s.persistReboot(now)
	} else if _, ok := hwE.(HWReboot); ok {
		rebootPersisted = s.persistReboot(now)
	}

	switch a := apA.(type) {
	case APEnter:
		s.led.RecordAPToggle(true, now, a.Reason)
	case APExit:
		s.led.RecordAPToggle(false, now, a.Reason)
	}
	return rebootPersisted
}

// persistReboot writes a single reboot timestamp to the persistent ledger
// and reports whether the write succeeded. Callers MUST gate the actual
// systemctl reboot on this return value — firing a reboot whose timestamp
// was not persisted creates a reboot loop (next boot reads the stale
// ledger and the same fault re-fires).
func (s *Supervisor) persistReboot(now time.Time) bool {
	if err := s.led.RecordReboot(now); err != nil {
		log.Printf("ERROR: net-supervisor: persist reboot ledger failed (%v) — SUPPRESSING reboot to avoid loop on next boot", err)
		return false
	}
	return true
}

// act dispatches actuators for the decided actions. Each side-effecting
// call runs in its own goroutine; outcomes observed by next tick's probe.
//
// Sequencing rule: when the same tick decides both APExit and a WiFi
// Bounce, the Exit MUST complete before the Bounce — bounceWiFi refuses
// to run while the AP is active, but recordIntent has already consumed
// a bounce slot and updated LastBounceAt → without sequencing the device
// enters a 90s quiet period with no actual bounce having happened. We
// chain them in a single goroutine instead of two concurrent ones.
//
// rebootPersisted gates the Reboot fire — see recordIntent. recordedAt
// is the tick timestamp that was written to the ledger; passed to
// fireReboot so it can refund the entry if the actuator returns
// ErrRebootDeferred.
func (s *Supervisor) act(ctx context.Context, recordedAt time.Time, hwW, hwE HWAction, apA APAction, rebootPersisted bool) {
	_, apExiting := apA.(APExit)
	wifiBounce, wifiBouncing := hwW.(HWBounce)

	// WiFi bounce: chain after APExit if both are decided this tick.
	if s.devAct != nil && wifiBouncing {
		if apExiting && s.apAct != nil {
			go func() {
				s.fireAPExit(ctx)
				s.fireBounce(ctx, wifiBounce)
			}()
		} else {
			go s.fireBounce(ctx, wifiBounce)
		}
	}

	if s.devAct != nil {
		if act, ok := hwE.(HWBounce); ok {
			go s.fireBounce(ctx, act)
		}
		for _, a := range []HWAction{hwW, hwE} {
			if act, ok := a.(HWReconnect); ok {
				go s.fireReconnect(act)
			}
		}
	}
	if s.sysAct != nil && rebootPersisted {
		if act, ok := hwW.(HWReboot); ok {
			go s.fireReboot(ctx, recordedAt, "wifi: "+act.Reason)
		} else if act, ok := hwE.(HWReboot); ok {
			go s.fireReboot(ctx, recordedAt, "eth: "+act.Reason)
		}
	}
	if s.apAct != nil {
		switch apA.(type) {
		case APEnter:
			go s.fireAPEnter(ctx)
		case APExit:
			// Already chained above when paired with WiFi Bounce.
			if !wifiBouncing {
				go s.fireAPExit(ctx)
			}
		}
	}
}

func (s *Supervisor) fireBounce(ctx context.Context, act HWBounce) {
	bctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	log.Printf("INFO: net-supervisor: Bounce(%s) — reason=%q", act.Device, act.Reason)
	if err := s.devAct.Bounce(bctx, act.Device); err != nil {
		log.Printf("ERROR: net-supervisor: Bounce(%s) failed: %v", act.Device, err)
	}
}

func (s *Supervisor) fireReconnect(act HWReconnect) {
	for _, port := range act.Ports {
		log.Printf("INFO: net-supervisor: Reconnect(%s) — reason=%q", port.Iface, act.Reason)
		if err := s.devAct.Reconnect(act.Device, port); err != nil {
			log.Printf("ERROR: net-supervisor: Reconnect(%s) failed: %v", port.Iface, err)
		}
	}
}

func (s *Supervisor) fireReboot(ctx context.Context, recordedAt time.Time, reason string) {
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := s.sysAct.Reboot(rctx, reason)
	if err == nil {
		return
	}
	if errors.Is(err, ErrRebootDeferred) {
		// Actuator declined because SystemBusy flipped between tick-time
		// (where decideHW already gated) and fire-time. Refund the ledger
		// entry — otherwise the budget is consumed without an actual
		// reboot, starving future legitimate escalations for 2h.
		log.Printf("INFO: net-supervisor: Reboot deferred (%v) — refunding ledger entry %s", err, recordedAt)
		if uerr := s.led.UndoLastReboot(recordedAt); uerr != nil {
			log.Printf("WARN: net-supervisor: refund persist failed (%v) — budget will recover via 2h window", uerr)
		}
		return
	}
	log.Printf("ERROR: net-supervisor: Reboot failed: %v", err)
}

func (s *Supervisor) fireAPEnter(ctx context.Context) {
	actx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	log.Printf("INFO: net-supervisor: APEnter")
	if err := s.apAct.Enter(actx); err != nil {
		log.Printf("ERROR: net-supervisor: APEnter failed: %v", err)
	}
}

func (s *Supervisor) fireAPExit(ctx context.Context) {
	actx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	log.Printf("INFO: net-supervisor: APExit")
	if err := s.apAct.Exit(actx); err != nil {
		log.Printf("ERROR: net-supervisor: APExit failed: %v", err)
	}
}

func (s *Supervisor) isAPActive() bool {
	if s.apAct == nil {
		return false
	}
	return s.apAct.Active()
}

func apReasonFor(a APAction, intent UserIntent, apActive bool) string {
	if intent.ForceAP {
		return "user-forced"
	}
	if apActive {
		return "recovery"
	}
	if _, ok := a.(APEnter); ok {
		return "recovery"
	}
	return ""
}

func (s *Supervisor) recordNetworkTransition(tick Tick, snap Snapshot) {
	if s.transition == nil {
		return
	}
	state := buildNetworkTransitionState(tick, snap)
	evt, changed, wakes := s.transition.record(state)
	// Publish the initial observation too. A WebSocket client can subscribe
	// while the first asynchronous probe is still running; without this wake it
	// would retain the empty startup snapshot until a later network transition.
	if evt.Generation != 0 && s.bus != nil {
		s.bus.Publish(events.Event{
			Topic:   events.TopicNetworkTransition,
			Payload: evt,
		})
	}
	if changed {
		log.Printf("INFO: net-supervisor.transition: gen=%d reasons=%s uplink=%s iface=%s route_observed=%t route=%t/%s dns_observed=%t dns=%t/%s connectivity=%s lan=%s",
			evt.Generation,
			networkTransitionReasonLog(evt.Reasons),
			evt.Current.ActiveUplink,
			evt.Current.ActiveUplinkIface,
			evt.Current.DefaultRouteObserved,
			evt.Current.DefaultRouteKnown,
			evt.Current.DefaultRouteIface,
			evt.Current.DNSDefaultObserved,
			evt.Current.DNSDefaultKnown,
			evt.Current.DNSDefaultIface,
			evt.Current.Connectivity,
			networkTransitionLANLog(evt.Current.Interfaces),
		)
	}
	for _, wake := range wakes {
		go wake()
	}
}

func networkTransitionReasonLog(reasons []NetworkTransitionReason) string {
	if len(reasons) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		parts = append(parts, string(reason))
	}
	return strings.Join(parts, ",")
}

func networkTransitionLANLog(ifaces []NetworkInterfaceState) string {
	var parts []string
	for _, iface := range ifaces {
		switch iface.Role {
		case InterfaceRoleLAN, InterfaceRoleWANLAN, InterfaceRoleUnknown:
			parts = append(parts, iface.Iface+"="+string(iface.Role))
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ",")
}

func (s *Supervisor) TransitionDeltaSince(lastIngested uint64) (NetworkTransitionDelta, bool) {
	if s.transition == nil {
		return NetworkTransitionDelta{}, false
	}
	return s.transition.deltaSince(lastIngested)
}

func (s *Supervisor) SubscribeNetworkTransitionWake(cb func()) func() {
	if s.transition == nil {
		return func() {}
	}
	return s.transition.subscribeWake(cb)
}

func (s *Supervisor) CurrentNetworkState() (NetworkTransitionState, uint64, bool) {
	if s.transition == nil {
		return NetworkTransitionState{}, 0, false
	}
	return s.transition.current()
}

func logTick(t Tick, hwW, hwE HWAction, apA APAction) {
	wifi := t.Devices[DeviceWiFi]
	eth := t.Devices[DeviceEthernet]
	log.Printf("INFO: net-supervisor.tick: uplink=%s l3=%s nmconn=%s busy=%v wifi=[hw=%s cfg=%s gw=%s rfkill_hard=%v lost_routes=%q] eth=[hw=%s cfg=%s gw=%s carrier=%v lost_routes=%q] decisions=[wifi=%s eth=%s ap=%s]",
		t.ActiveUplink, t.L3Probe, t.NMConn, t.SystemBusy,
		wifi.HWHealth, wifi.ConfigHealth, wifi.GwReachable, wifi.RfkillHard, ifaceNames(wifi.LostRoutes),
		eth.HWHealth, eth.ConfigHealth, eth.GwReachable, eth.LinkUp, ifaceNames(eth.LostRoutes),
		hwActionString(hwW), hwActionString(hwE), apActionString(apA),
	)
}

func ifaceNames(ports []PortRef) string {
	names := make([]string, 0, len(ports))
	for _, port := range ports {
		names = append(names, port.Iface)
	}
	return strings.Join(names, ",")
}

func hwActionString(a HWAction) string {
	switch v := a.(type) {
	case HWBounce:
		return "bounce(" + v.Device.String() + ")"
	case HWReconnect:
		return "reconnect(" + ifaceNames(v.Ports) + ")"
	case HWReboot:
		return "reboot"
	default:
		return "wait"
	}
}

func apActionString(a APAction) string {
	switch a.(type) {
	case APEnter:
		return "enter"
	case APExit:
		return "exit"
	default:
		return "unchanged"
	}
}

// ----- Construction helpers -----

// BuildSupervisor wires the production probe stack against a private dbus
// connection. Used from gin_server.go.
//
// The caller must subsequently:
//   - call SetActuators (typically by calling WireActuators below or
//     building actuators directly)
//   - call SetEventBus(bus) for typed topology and signal events
//   - call EnableActuation(true) once the cutover is complete
func BuildSupervisor(_ context.Context, r runner.CommandRunner, sys SystemState) (*Supervisor, error) {
	cli, err := nmclient.NewPrivateDBusClient(r)
	if err != nil {
		return nil, err
	}
	prober := NewProber(cli, r, sys)
	store := NewLedgerStore()
	sup := NewSupervisor(prober, store, sys)
	sup.closer = cli
	return sup, nil
}

// WireActuators constructs and installs the production actuators. Caller
// supplies the AP manager (existing one from manager.go); the device-path
// resolver reads from the prober's most recent observation. prescanFn
// (optional) primes the WiFi scan cache before AP entry so the captive
// portal has a network list to display.
func (s *Supervisor) WireActuators(nm nmclient.Client, r runner.CommandRunner, apMgr *ap.Manager, prescanFn func(ctx context.Context) error) {
	pathFn := func(k DeviceKind) dbus.ObjectPath {
		s.prober.mu.Lock()
		defer s.prober.mu.Unlock()
		return s.prober.devicePath[k]
	}
	ifaceFn := func(k DeviceKind) string {
		t := s.LastTick()
		if obs, ok := t.Devices[k]; ok {
			return obs.Iface
		}
		return ""
	}
	wifiDeviceFn := func() (dbus.ObjectPath, net.HardwareAddr, bool) {
		path := pathFn(DeviceWiFi)
		if path == "" {
			return "", nil, false
		}
		// Fetch the MAC from nmclient — required by ap.Manager.Start.
		devs, err := nm.WiFiDevices()
		if err != nil || len(devs) == 0 {
			return "", nil, false
		}
		return devs[0].Path, devs[0].HWAddress, true
	}

	devAct := NewDeviceActuator(nm, r, pathFn, ifaceFn, func() bool { return s.isAPActive() })
	apAct := NewAPModeActuator(apMgr, wifiDeviceFn, prescanFn)
	sysAct := NewSystemActuator(r, s.sys)
	s.SetActuators(devAct, apAct, sysAct)
}

func summarizeBounces(b map[DeviceKind][]time.Time) string {
	if len(b) == 0 {
		return "{}"
	}
	parts := make([]string, 0, len(b))
	for k, v := range b {
		parts = append(parts, fmt.Sprintf("%s=%d", k, len(v)))
	}
	return "{" + strings.Join(parts, ",") + "}"
}
