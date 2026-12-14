package egress

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPatterns(t *testing.T) {
	for _, p := range []string{"pypi.org", "*.github.com", "1.2.3.4", "::1", "a-b.example.co.uk"} {
		if err := ValidPattern(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"*", "*.com", "PyPI.org", " pypi.org", "a..b", "-a.com", "a_b.com", "*.*.com", "", "evil.com/"} {
		if ValidPattern(p) == nil {
			t.Errorf("%q should be invalid", p)
		}
	}
	admin := []string{"*.github.com", "pypi.org"}
	cases := map[string]bool{"api.github.com": true, "a.b.github.com": true, "github.com": false, "evilgithub.com": false,
		"pypi.org": true, "x.pypi.org": false, "github.com.evil.com": false}
	for h, want := range cases {
		if Match(h, admin) != want {
			t.Errorf("Match(%q) = %v", h, !want)
		}
	}
	if !Covered("api.github.com", admin) || !Covered("*.api.github.com", admin) || !Covered("pypi.org", admin) ||
		Covered("*.com", admin) || Covered("github.com", admin) || Covered("*.pypi.org", admin) {
		t.Error("Covered is wrong")
	}
	if NormalizeHost("PyPI.org.") != "pypi.org" || NormalizeHost("[::1]") != "::1" || NormalizeHost("a b") != "" || NormalizeHost("fe80::1%eth0") != "" {
		t.Error("NormalizeHost is wrong")
	}
}

func TestPublicIP(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "::1", "fd00::1", "::ffff:10.0.0.1", "0.0.0.0", "64:ff9b::a00:1"} {
		if PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s must not be public", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "2606:4700::1111"} {
		if !PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("%s should be public", s)
		}
	}
}

func TestGrantSealOpen(t *testing.T) {
	key := DeriveKey([]byte("pepper-0123456789abcdef0123456789"))
	g := Grant{ID: "x", Session: "s", User: "u", Exp: time.Now().Add(time.Minute).Unix(), Narrow: true, Hosts: []string{"pypi.org"}}
	tok, err := Seal(key, g)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(key, tok, time.Now())
	if err != nil || got.Session != "s" || !got.Narrow || got.Hosts[0] != "pypi.org" {
		t.Fatalf("open: %+v %v", got, err)
	}
	// Any change to the payload breaks the signature.
	p, sig, _ := strings.Cut(tok, ".")
	raw, _ := base64.RawURLEncoding.DecodeString(p)
	forged := base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(raw), "pypi.org", "evil.com", 1)))
	if _, err := Open(key, forged+"."+sig, time.Now()); err == nil {
		t.Fatal("forged grant accepted")
	}
	if _, err := Open(DeriveKey([]byte("other")), tok, time.Now()); err == nil {
		t.Fatal("grant accepted with another key")
	}
	if _, err := Open(key, tok, time.Now().Add(2*time.Minute)); err != errExpired {
		t.Fatalf("expired: %v", err)
	}
	for _, bad := range []string{"", ".", "a.b", strings.Repeat("a", maxTokenBytes+1)} {
		if _, err := Open(key, bad, time.Now()); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestIssuerURL(t *testing.T) {
	key := DeriveKey([]byte("k"))
	i := &Issuer{Key: key, Address: "egress-relay:3128"}
	u, err := i.ProxyURL("s1", "u1", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	pu, err := url.Parse(u)
	if err != nil || pu.Host != "egress-relay:3128" || pu.User.Username() != "harness" {
		t.Fatalf("url %q: %v", u, err)
	}
	pw, _ := pu.User.Password()
	g, err := Open(key, pw, time.Now())
	if err != nil || g.Narrow || g.Session != "s1" {
		t.Fatalf("grant: %+v %v", g, err)
	}
	i.Resolve, i.Address = true, "localhost:3128"
	if u, err = i.ProxyURL("s", "u", []string{}, time.Minute); err != nil || strings.Contains(u, "localhost") {
		t.Fatalf("resolved url %q: %v", u, err)
	}
}

// fixture runs the proxy with name resolution and dialing redirected to a
// local upstream, so tests never touch the network.
type fixture struct {
	key    []byte
	proxy  *Proxy
	srv    *httptest.Server
	mu     sync.Mutex
	audits []Decision
	dialed []string
}

func newFixture(t *testing.T, upstream string) *fixture {
	f := &fixture{key: DeriveKey([]byte("test"))}
	f.proxy = &Proxy{
		Key: f.key, Allowed: []string{"*.example.com", "pypi.org", "internal.test"}, Ports: []int{443, 80},
		Audit: func(d Decision) { f.mu.Lock(); f.audits = append(f.audits, d); f.mu.Unlock() },
		Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "internal.test" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("169.254.169.254")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			f.mu.Lock()
			f.dialed = append(f.dialed, addr)
			f.mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, upstream)
		},
	}
	f.srv = httptest.NewServer(f.proxy)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) token(t *testing.T, narrow bool, hosts ...string) string {
	tok, err := Seal(f.key, Grant{ID: fmt.Sprint(time.Now().UnixNano()), Session: "s", User: "u",
		Exp: time.Now().Add(time.Minute).Unix(), Narrow: narrow, Hosts: hosts})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// connect sends a CONNECT and returns the status code and the connection.
func (f *fixture) connect(t *testing.T, tok, target string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", f.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	auth := ""
	if tok != "" {
		auth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("harness:"+tok)) + "\r\n"
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", target, target, auth)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
	}
	return resp.StatusCode, c, br
}

func echoServer(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

func TestProxyConnect(t *testing.T) {
	f := newFixture(t, echoServer(t))
	if code, _, _ := f.connect(t, "", "api.example.com:443"); code != 407 {
		t.Fatalf("no grant: %d", code)
	}
	if code, _, _ := f.connect(t, "forged.token", "api.example.com:443"); code != 407 {
		t.Fatalf("bad grant: %d", code)
	}
	tok := f.token(t, false)
	for target, want := range map[string]int{
		"evil.com:443":       403, // not allowlisted
		"api.example.com:22": 403, // port
		"example.com:443":    403, // wildcard excludes the apex
		"internal.test:443":  502, // resolves only to private/metadata addresses
		"10.0.0.1:443":       403, // IP literal not listed
		"api.example.com:0":  400,
		"bad_host!.com:443":  400,
	} {
		if code, _, _ := f.connect(t, tok, target); code != want {
			t.Errorf("%s: got %d, want %d", target, code, want)
		}
	}
	code, c, br := f.connect(t, tok, "API.Example.com.:443")
	if code != 200 {
		t.Fatalf("allowed CONNECT: %d", code)
	}
	fmt.Fprint(c, "ping\n")
	if line, err := br.ReadString('\n'); err != nil || line != "ping\n" {
		t.Fatalf("tunnel echo: %q %v", line, err)
	}
	f.mu.Lock()
	dialed := append([]string(nil), f.dialed...)
	f.mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "93.184.215.14:443" {
		t.Fatalf("dialed %v; want only the public address", dialed)
	}

	// A project grant narrows the admin list; it can never widen it.
	narrow := f.token(t, true, "pypi.org", "evil.com")
	if code, _, _ := f.connect(t, narrow, "api.example.com:443"); code != 403 {
		t.Fatalf("narrowed: %d", code)
	}
	if code, _, _ := f.connect(t, narrow, "evil.com:443"); code != 403 {
		t.Fatalf("project cannot widen: %d", code)
	}
	if code, _, _ := f.connect(t, narrow, "pypi.org:443"); code != 200 {
		t.Fatalf("narrowed allowed host: %d", code)
	}
	if code, _, _ := f.connect(t, f.token(t, true), "pypi.org:443"); code != 403 {
		t.Fatalf("empty project list must allow nothing: %d", code)
	}
}

func TestProxyAuditDedupe(t *testing.T) {
	f := newFixture(t, echoServer(t))
	tok := f.token(t, false)
	for range 3 {
		f.connect(t, tok, "evil.com:443")
		f.connect(t, tok, "pypi.org:443")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.audits) != 2 {
		t.Fatalf("audits = %d, want one per host and outcome", len(f.audits))
	}
	for _, d := range f.audits {
		if d.Grant.Session != "s" || d.Grant.User != "u" || (d.Host == "evil.com") == d.Allowed {
			t.Fatalf("bad audit %+v", d)
		}
	}
}

func TestProxyHTTPForward(t *testing.T) {
	var gotAuth, gotHost string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotHost = r.Header.Get("Proxy-Authorization"), r.Host
		fmt.Fprint(w, "hello")
	}))
	defer up.Close()
	f := newFixture(t, up.Listener.Addr().String())
	pu, _ := url.Parse(f.srv.URL)
	pu.User = url.UserPassword("harness", f.token(t, false))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	resp, err := client.Get("http://pypi.org/simple/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello" || gotAuth != "" || gotHost != "pypi.org" {
		t.Fatalf("forward: %d %q auth=%q host=%q", resp.StatusCode, body, gotAuth, gotHost)
	}
	resp, err = client.Get("http://evil.com/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("blocked forward: %d", resp.StatusCode)
	}
}

func TestProxyConnLimit(t *testing.T) {
	f := newFixture(t, echoServer(t))
	f.proxy.MaxConns = 2
	tok := f.token(t, false)
	for i := range 2 {
		if code, _, _ := f.connect(t, tok, "pypi.org:443"); code != 200 {
			t.Fatalf("conn %d: %d", i, code)
		}
	}
	if code, _, _ := f.connect(t, tok, "pypi.org:443"); code != 429 {
		t.Fatalf("over limit: %d", code)
	}
}

func TestRelay(t *testing.T) {
	echo := echoServer(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Relay(ctx, addr, echo, 4) }()
	var c net.Conn
	var err error
	for range 50 {
		if c, err = net.Dial("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(c, "relay\n")
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "relay\n" {
		t.Fatalf("relay echo: %q %v", line, err)
	}
	c.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not stop")
	}
}

func TestProxyAuditCap(t *testing.T) {
	f := newFixture(t, echoServer(t))
	tok := f.token(t, false)
	for i := range maxAuditsPerGrant + 20 {
		f.connect(t, tok, fmt.Sprintf("h%d.evil.com:443", i))
	}
	f.mu.Lock()
	n := len(f.audits)
	f.mu.Unlock()
	if n != maxAuditsPerGrant {
		t.Fatalf("audits = %d, want the cap %d", n, maxAuditsPerGrant)
	}
	// Another command still gets audited.
	f.connect(t, f.token(t, false), "pypi.org:443")
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.audits) != maxAuditsPerGrant+1 {
		t.Fatalf("a new grant must be audited: %d", len(f.audits))
	}
}
