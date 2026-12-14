package fcproto

import (
	"bufio"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestForward(t *testing.T) {
	// The "host": an echo server that upper-cases each line.
	host, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	go func() {
		for {
			c, err := host.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					io.WriteString(c, strings.ToUpper(line))
				}
			}()
		}
	}()
	var dials atomic.Int32
	dial := func() (io.ReadWriteCloser, error) {
		dials.Add(1)
		return net.Dial("tcp", host.Addr().String())
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { Forward(ln, dial, 2); close(done) }()

	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(c, "hello\n")
		c.SetDeadline(time.Now().Add(5 * time.Second))
		got, err := bufio.NewReader(c).ReadString('\n')
		if err != nil || got != "HELLO\n" {
			t.Fatalf("relay %d: %q %v", i, got, err)
		}
		c.Close()
	}
	if dials.Load() != 3 {
		t.Fatalf("dials %d", dials.Load())
	}
	ln.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Forward did not return after the listener closed")
	}
}

func TestProxyEnv(t *testing.T) {
	if ProxyEnv("") != nil {
		t.Fatal("no URL, no env")
	}
	env := strings.Join(ProxyEnv("http://harness:g@127.0.0.1:3128"), " ")
	for _, n := range ProxyEnvNames() {
		if !strings.Contains(env, n+"=") {
			t.Fatalf("missing %s in %s", n, env)
		}
	}
}
