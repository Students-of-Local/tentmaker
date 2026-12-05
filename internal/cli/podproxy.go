package cli

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// ---------------------------------------------------------------- podnet-proxy

// cmdPodnetProxy forwards TCP connections inside podman's isolated network
// namespace (podnet) to a loopback target (pasta's local Actions cache port).
// Containers on netavark bridge networks reach host.containers.internal on
// non-loopback interfaces; pasta -T binds only 127.0.0.1 inside podnet.
func (a *app) cmdPodnetProxy(args []string) (any, error) {
	f := a.flags("podnet-proxy", commands["podnet-proxy"].usage)
	listen := f.String("listen", ":7437", "address to listen on inside podnet")
	target := f.String("target", "127.0.0.1:7436", "loopback target address")
	pos, err := a.parse(f, args)
	if err != nil {
		return nil, err
	}
	if len(pos) > 0 || *listen == "" || *target == "" {
		return nil, usage("usage: tentmaker podnet-proxy --listen ADDR --target 127.0.0.1:PORT", "podnet-proxy needs --listen and a loopback --target")
	}
	ap, err := netip.ParseAddrPort(*target)
	if err != nil || !ap.Addr().IsLoopback() {
		return nil, usage("use a loopback --target such as 127.0.0.1:7436", "podnet-proxy target %q is not a loopback address", *target)
	}
	if err := runTCPProxy(a.ctx, *listen, ap.String()); err != nil {
		return nil, fail("", "podnet-proxy: %v", err)
	}
	return map[string]any{"ok": true}, nil
}

const maxProxyConns = 256

// halfCloseGrace bounds how long the reverse copy waits after one side of a
// proxied TCP connection closes, preventing stalled half-closed clients from
// pinning sockets and goroutines across long-lived proxy sessions.
var halfCloseGrace = 5 * time.Second

func runTCPProxy(ctx context.Context, listenAddr, targetAddr string) error {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	defer ln.Close()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	sem := make(chan struct{}, maxProxyConns)
	var wg sync.WaitGroup
	for {
		src, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				wg.Wait()
				return nil
			}
			return err
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = src.Close()
			continue
		}
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer func() { <-sem }()
			defer c.Close()
			dst, err := dialer.DialContext(ctx, "tcp", targetAddr)
			if err != nil {
				return
			}
			defer dst.Close()
			pipeConns(ctx, c, dst)
		}(src)
	}
}

func pipeConns(ctx context.Context, a, b net.Conn) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = a.Close()
			_ = b.Close()
		case <-done:
		}
	}()
	var wg sync.WaitGroup
	wg.Add(2)
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		// Bound how long the peer can hold the reverse half open.
		_ = dst.SetReadDeadline(time.Now().Add(halfCloseGrace))
	}
	go cp(b, a)
	go cp(a, b)
	wg.Wait()
	close(done)
}
