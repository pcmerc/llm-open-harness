package fcproto

import (
	"io"
	"net"
	"sync"
)

// Forward runs in the guest: it accepts the command's proxy connections on
// ln and relays each to the host's egress proxy through dial (a vsock
// connection to EgressVsockPort). At most maxConns relays run at once;
// further connections wait in the accept queue. It returns when ln is
// closed. The guest has no other route out, and the host checks every
// request's grant, so this only carries bytes.
func Forward(ln net.Listener, dial func() (io.ReadWriteCloser, error), maxConns int) {
	if maxConns < 1 {
		maxConns = 1
	}
	sem := make(chan struct{}, maxConns)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		sem <- struct{}{}
		c, err := ln.Accept()
		if err != nil {
			<-sem
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			relay(c, dial)
		}()
	}
}

type closeWriter interface{ CloseWrite() error }

func relay(c net.Conn, dial func() (io.ReadWriteCloser, error)) {
	defer c.Close()
	up, err := dial()
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(up, c)
		// Pass the client's end of stream on without cutting the reply.
		if cw, ok := up.(closeWriter); ok {
			_ = cw.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(c, up)
	// The host side ended: stop the other direction too.
	c.Close()
	up.Close()
	<-done
}
