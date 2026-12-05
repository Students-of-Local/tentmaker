package cli

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestPodnetProxyForwardsAndShutsDown(t *testing.T) {
	// Echo server on loopback simulating pasta's 127.0.0.1:7436.
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	// Reserve a free port for the proxy.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listenAddr := probe.Addr().String()
	probe.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runTCPProxy(ctx, listenAddr, backend.Addr().String()) }()

	var conn net.Conn
	for i := 0; i < 50; i++ {
		conn, err = net.DialTimeout("tcp", listenAddr, 100*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		cancel()
		t.Fatalf("proxy did not listen on %s: %v", listenAddr, err)
	}
	want := "GET /twirp/cache HTTP/1.1\r\nHost: host.containers.internal:7437\r\n\r\n"
	if _, err := io.WriteString(conn, want); err != nil {
		t.Fatal(err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	got, err := io.ReadAll(conn)
	conn.Close()
	if err != nil || string(got) != want {
		t.Fatalf("round-trip = %q (%v), want %q", got, err, want)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("proxy exit: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("proxy did not exit on cancel")
	}
}

func TestPodnetProxyRefusesNonLoopbackTarget(t *testing.T) {
	f := newFixture(t)
	if code := f.run("", "podnet-proxy", "--listen", "127.0.0.1:0", "--target", "192.0.2.1:7436"); code != ExitUsage {
		t.Fatalf("non-loopback target exited %d, want ExitUsage (%d): %s %s", code, ExitUsage, f.stdout, f.stderr)
	}
}
