package services

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type fixedCertProvider struct{ cert *tls.Certificate }

func (p fixedCertProvider) GetCertificate(string) (*tls.Certificate, error) { return p.cert, nil }

// startEchoMux starts a mux that forwards portal.example.com to an echo server
// and returns the mux's address.
func startEchoMux(t *testing.T, handshakeTimeout time.Duration) string {
	t.Helper()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()

	certs := httptest.NewTLSServer(http.NotFoundHandler()) // lends its certificate
	defer certs.Close()

	mux := NewTlsMux(nil)
	mux.handshakeTimeout = handshakeTimeout
	mux.SetCertProvider(fixedCertProvider{&certs.TLS.Certificates[0]})
	mux.UpdateConfig("portal.example.com", "example.com", echo.Addr().(*net.TCPAddr).Port)
	port, err := mux.Start()
	if err != nil {
		t.Fatalf("start mux: %v", err)
	}
	t.Cleanup(mux.Stop)
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func TestTLSMuxClosesUnfinishedHandshake(t *testing.T) {
	conn, err := net.Dial("tcp", startEchoMux(t, 200*time.Millisecond))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("got %v, want the mux to close the connection", err)
	}
}

func TestTLSMuxKeepsConnectionPastHandshakeTimeout(t *testing.T) {
	const timeout = 500 * time.Millisecond
	conn, err := tls.Dial("tcp", startEchoMux(t, timeout), &tls.Config{ServerName: "portal.example.com", InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	time.Sleep(2 * timeout)

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "ping" {
		t.Fatalf("got %q, %v after an idle spell, want the echo", reply, err)
	}
}
