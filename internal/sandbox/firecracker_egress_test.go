package sandbox

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/egress"
	"github.com/pcmerc/llm-open-harness/internal/sandbox/fcproto"
)

// fakeGuest emulates Firecracker plus fc-agent: it answers the host's
// CONNECT on the vsock UDS, and for a request with a proxy URL relays the
// command's proxy connections to "<uds>_1025" exactly as the agent does
// (with fcproto.Forward), then runs probe instead of a shell command.
func fakeGuest(t *testing.T, probe func(proxy *url.URL) string) (string, func()) {
	dir, _ := os.MkdirTemp("", "fc")
	sock := filepath.Join(dir, "v.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(dir, "guest-ws")
	os.Mkdir(ws, 0o755)
	run := func(ctx context.Context, req fcproto.Request, _ string) fcproto.Response {
		if req.ProxyURL == "" {
			return fcproto.Response{Stdout: probe(nil)}
		}
		relay, err := net.Listen("tcp", "127.0.0.1:0") // stands in for 127.0.0.1:3128
		if err != nil {
			return fcproto.Response{ExitCode: -1, Error: err.Error()}
		}
		defer relay.Close()
		go fcproto.Forward(relay, func() (io.ReadWriteCloser, error) {
			return net.Dial("unix", sock+"_1025") // Firecracker's guest-initiated path
		}, 8)
		u, _ := url.Parse(req.ProxyURL)
		if u.Host != fcproto.GuestProxyAddr {
			return fcproto.Response{ExitCode: -1, Error: "proxy URL is not the guest relay: " + u.Host}
		}
		u.Host = relay.Addr().String()
		return fcproto.Response{Stdout: probe(u)}
	}
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		if line, _ := br.ReadString('\n'); line != "CONNECT 1024\n" {
			return
		}
		io.WriteString(c, "OK 1073741824\n")
		fcproto.Serve(struct {
			io.Reader
			io.Writer
		}{br, c}, ws, run, fcproto.DefaultLimits)
	}()
	return sock, func() { ln.Close(); os.RemoveAll(dir) }
}

func TestFirecrackerEgressOverVsock(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello-vm")
	}))
	defer upstream.Close()
	key := egress.DeriveKey([]byte("pepper"))
	var mu sync.Mutex
	var audits []egress.Decision
	p := &egress.Proxy{Key: key, Allowed: []string{"allowed.example.com"}, Ports: []int{80}, MaxConns: 4,
		Audit: func(d egress.Decision) { mu.Lock(); audits = append(audits, d); mu.Unlock() },
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, upstream.Listener.Addr().String())
		}}
	hs := egress.NewServer("", p)
	defer hs.Close()

	cfg := config.Sandbox{Network: "proxy", Memory: "512m", CPUs: "1", Timeout: 30 * time.Second, Egress: config.Egress{MaxConnections: 4}}
	var sock string
	probe := func(proxy *url.URL) string {
		if proxy == nil {
			_, err := os.Stat(sock + "_1025")
			return fmt.Sprintf("no-proxy socket-exists=%v", err == nil)
		}
		c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 10 * time.Second}
		var out []string
		for _, target := range []string{"http://allowed.example.com/", "http://blocked.example.org/"} {
			resp, err := c.Get(target)
			if err != nil {
				out = append(out, "err:"+err.Error())
				continue
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			out = append(out, fmt.Sprintf("%d:%s", resp.StatusCode, strings.TrimSpace(string(b))))
		}
		// Without the grant the host proxy refuses.
		bare := *proxy
		bare.User = nil
		c = &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&bare)}, Timeout: 10 * time.Second}
		if resp, err := c.Get("http://allowed.example.com/"); err == nil {
			out = append(out, fmt.Sprintf("nogrant:%d", resp.StatusCode))
			resp.Body.Close()
		}
		return strings.Join(out, " ")
	}
	fc := NewFirecrackerForTest(cfg, func(ctx context.Context, id string) (string, func(), error) {
		s, stop := fakeGuest(t, probe)
		sock = s
		return s, stop, nil
	})
	var served atomic.Int32
	fc.SetEgress(func(ln net.Listener) { served.Add(1); _ = hs.Serve(ln) })

	iss := &egress.Issuer{Key: key, Address: fcproto.GuestProxyAddr}
	purl, err := iss.ProxyURL("s1", "u1", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	res, err := fc.Exec(context.Background(), Request{Command: "probe", Workspace: t.TempDir(), ProxyURL: purl})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Stdout, "200:hello-vm 403:") || !strings.Contains(res.Stdout, "not in the sandbox allowlist") || !strings.HasSuffix(res.Stdout, " nogrant:407") {
		t.Fatalf("guest saw: %q (stderr %q)", res.Stdout, res.Stderr)
	}
	mu.Lock()
	n := len(audits)
	mu.Unlock()
	if served.Load() != 1 || n < 2 {
		t.Fatalf("served %d, audits %d", served.Load(), n)
	}
	// The host socket is gone once the command ends.
	if c, err := net.Dial("unix", sock+"_1025"); err == nil {
		c.Close()
		t.Fatal("egress socket still accepting after the VM stopped")
	}

	// No grant: no socket, and the guest gets no proxy URL.
	res, err = fc.Exec(context.Background(), Request{Command: "probe", Workspace: t.TempDir()})
	if err != nil || res.Stdout != "no-proxy socket-exists=false" {
		t.Fatalf("no grant: %q %v", res.Stdout, err)
	}

	// A grant without a configured proxy fails closed.
	fc.SetEgress(nil)
	if _, err := fc.Exec(context.Background(), Request{Command: "probe", Workspace: t.TempDir(), ProxyURL: purl}); err == nil {
		t.Fatal("grant without an egress server must fail")
	}
}

func TestLimitListener(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := newLimitListener(inner, 1)
	defer ln.Close()
	accepted := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	c1, _ := net.Dial("tcp", inner.Addr().String())
	defer c1.Close()
	c2, _ := net.Dial("tcp", inner.Addr().String())
	defer c2.Close()
	first := <-accepted
	select {
	case <-accepted:
		t.Fatal("second connection accepted over the limit")
	case <-time.After(200 * time.Millisecond):
	}
	first.Close()
	select {
	case c := <-accepted:
		c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("slot not released on close")
	}
}
