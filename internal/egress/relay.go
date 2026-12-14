package egress

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"time"
)

// Relay forwards TCP connections from listen to the single address to. It
// runs in a small container attached both to the sandboxes' internal
// network and to a network where the harness proxy is reachable, so the
// sandboxes can reach the proxy and nothing else (not even the harness API).
func Relay(ctx context.Context, listen, to string, maxConns int) error {
	if maxConns <= 0 {
		maxConns = 1024
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", listen)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	slog.Info("egress relay listening", "listen", ln.Addr().String(), "to", to)
	sem := make(chan struct{}, maxConns)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Warn("egress relay accept", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			c.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			relayConn(ctx, c, to)
		}()
	}
}

func relayConn(ctx context.Context, down net.Conn, to string) {
	defer down.Close()
	d := net.Dialer{Timeout: dialTimeout}
	up, err := d.DialContext(ctx, "tcp", to)
	if err != nil {
		slog.Warn("egress relay dial", "to", to, "err", err)
		return
	}
	defer up.Close()
	stop := context.AfterFunc(ctx, func() { up.Close(); down.Close() })
	defer stop()
	done := make(chan struct{}, 2)
	go func() { copyIdle(up, down, down); done <- struct{}{} }()
	go func() { copyIdle(down, up, up); done <- struct{}{} }()
	<-done
	select {
	case <-done:
	case <-time.After(halfCloseGrace):
	}
}
