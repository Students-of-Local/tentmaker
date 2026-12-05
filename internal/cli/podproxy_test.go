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

// When the backend closes its side of a connection and the client stalls
// without sending FIN, pipeConns still terminates within halfCloseGrace while
// ctx is still live, instead of leaking sockets and goroutines.
func TestPodnetProxyReapsHalfClosedPeer(t *testing.T) {
	old := halfCloseGrace
	halfCloseGrace = 80 * time.Millisecond
	t.Cleanup(func() { halfCloseGrace = old })

	lnA, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lnA.Close()
	lnB, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lnB.Close()

	// Client connects to proxy (lnA) and intentionally keeps its write half open.
	clientDone := make(chan net.Conn, 1)
	go func() {
		c, err := net.Dial("tcp", lnA.Addr().String())
		if err == nil {
			clientDone <- c
		}
	}()
	proxyA, err := lnA.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer proxyA.Close()
	clientConn := <-clientDone
	defer clientConn.Close()

	// Backend accepts from proxy (lnB), writes a response, and closes immediately.
	go func() {
		c, err := lnB.Accept()
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, "ok")
		_ = c.Close()
	}()
	proxyB, err := net.Dial("tcp", lnB.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer proxyB.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		pipeConns(ctx, proxyA, proxyB)
		close(done)
	}()

	got, err := io.ReadAll(clientConn)
	if err != nil || string(got) != "ok" {
		t.Fatalf("client read %q (%v), want ok", got, err)
	}
	// ctx is NOT cancelled: pipeConns must exit on its own via halfCloseGrace.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("pipeConns hung on a stalled half-closed client while ctx was still active")
	}
}
