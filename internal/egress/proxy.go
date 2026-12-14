package egress

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Decision is what the proxy did with one request, for the audit log.
type Decision struct {
	Grant   Grant
	Host    string
	Port    int
	Allowed bool
	Reason  string // why it was blocked
	Remote  string // sandbox address as seen by the proxy
}

// Proxy is the egress proxy. Configure the fields, then serve it with
// NewServer (or as an http.Handler in tests).
type Proxy struct {
	Key      []byte   // grant signing key (DeriveKey)
	Allowed  []string // admin host patterns
	Ports    []int    // allowed destination ports
	MaxConns int      // concurrent connections per grant; 0 = 32
	// Audit is called once per grant, host, port and outcome.
	Audit func(Decision)
	// Dial connects to a checked address. Default: a dialer that refuses
	// non-public addresses at connect time (so DNS rebinding can't bypass
	// the check). Tests replace it.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Lookup resolves a host name. Default: net.DefaultResolver.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)

	once   sync.Once
	mu     sync.Mutex
	conns  map[string]int
	grants map[string]*grantState // audit state per grant id
	rp     *httputil.ReverseProxy
}

const (
	dialTimeout = 10 * time.Second
	idleTimeout = 5 * time.Minute
	// Audit bounds: entries per command, and grants remembered before
	// expired ones are pruned.
	maxAuditsPerGrant = 100
	maxGrants         = 10000
	halfCloseGrace    = 30 * time.Second
)

func (p *Proxy) init() {
	p.once.Do(func() {
		p.conns = map[string]int{}
		p.grants = map[string]*grantState{}
		if p.MaxConns <= 0 {
			p.MaxConns = 32
		}
		if p.Lookup == nil {
			p.Lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			}
		}
		if p.Dial == nil {
			d := &net.Dialer{Timeout: dialTimeout, Control: func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				ip, err := netip.ParseAddr(host)
				if err != nil || !PublicIP(ip) {
					return fmt.Errorf("refusing to connect to non-public address %s", host)
				}
				return nil
			}}
			p.Dial = d.DialContext
		}
		p.rp = &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL = pr.In.URL
				pr.Out.Host = "" // send the URL's host, the one that was checked
				pr.Out.Header.Del("Proxy-Authorization")
			},
			Transport: &http.Transport{
				Proxy:                  nil, // never chain to another proxy: it would bypass the checks
				DialContext:            p.dialChecked,
				TLSHandshakeTimeout:    dialTimeout,
				ResponseHeaderTimeout:  2 * time.Minute,
				MaxResponseHeaderBytes: 64 << 10,
				IdleConnTimeout:        90 * time.Second,
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				http.Error(w, "harness egress: upstream error: "+err.Error(), http.StatusBadGateway)
			},
		}
	})
}

// grantState remembers which outcomes a grant already audited.
type grantState struct {
	exp     int64
	seen    map[string]bool
	dropped int
}

// NewServer wraps p in an http.Server with conservative timeouts.
func NewServer(addr string, p *Proxy) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    32 << 10,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
}

// dialChecked resolves host itself and dials the first public address.
// The dialer re-checks the address at connect time.
func (p *Proxy) dialChecked(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		lctx, cancel := context.WithTimeout(ctx, dialTimeout)
		ips, err = p.Lookup(lctx, host)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", host, err)
		}
	}
	var lastErr error = fmt.Errorf("%s has no public address", host)
	for _, ip := range ips {
		if !PublicIP(ip) {
			continue
		}
		c, err := p.Dial(ctx, "tcp", net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (p *Proxy) grant(r *http.Request) (Grant, error) {
	h := r.Header.Get("Proxy-Authorization")
	scheme, cred, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return Grant{}, errBadToken
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cred))
	if err != nil {
		return Grant{}, errBadToken
	}
	_, tok, ok := strings.Cut(string(raw), ":")
	if !ok {
		return Grant{}, errBadToken
	}
	return Open(p.Key, tok, time.Now())
}

// check decides whether g may reach host:port.
func (p *Proxy) check(g Grant, host string, port int) string {
	if !slices.Contains(p.Ports, port) {
		return "port not allowed"
	}
	if !Match(host, p.Allowed) {
		return "host not in the sandbox allowlist"
	}
	if g.Narrow && !Match(host, g.Hosts) {
		return "host not allowed by the project's network setting"
	}
	return ""
}

func (p *Proxy) audit(d Decision, exp int64) {
	if p.Audit == nil {
		return
	}
	key := d.Host + "|" + strconv.Itoa(d.Port) + "|" + strconv.FormatBool(d.Allowed)
	now := time.Now().Unix()
	p.mu.Lock()
	gs := p.grants[d.Grant.ID]
	if gs == nil {
		if len(p.grants) >= maxGrants {
			for id, g := range p.grants {
				if g.exp < now {
					delete(p.grants, id)
				}
			}
		}
		gs = &grantState{exp: exp, seen: map[string]bool{}}
		p.grants[d.Grant.ID] = gs
	}
	if gs.seen[key] {
		p.mu.Unlock()
		return
	}
	// A command probing many hosts must not flood the audit log (or this
	// map): after maxAuditsPerGrant entries, further attempts are only
	// counted, and logged once.
	if len(gs.seen) >= maxAuditsPerGrant {
		gs.dropped++
		first := gs.dropped == 1
		p.mu.Unlock()
		if first {
			slog.Warn("egress audit limit reached for a command; further attempts are not audited", "session", d.Grant.Session, "grant", d.Grant.ID)
		}
		return
	}
	gs.seen[key] = true
	p.mu.Unlock()
	p.Audit(d)
}

func (p *Proxy) acquire(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns[id] >= p.MaxConns {
		return false
	}
	p.conns[id]++
	return true
}

func (p *Proxy) release(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns[id]--; p.conns[id] <= 0 {
		delete(p.conns, id)
	}
}

// target returns the destination of a proxy request.
func target(r *http.Request) (host string, port int, err error) {
	var hp string
	switch {
	case r.Method == http.MethodConnect:
		hp = r.URL.Host
		if hp == "" {
			hp = r.Host
		}
	case r.URL.IsAbs():
		if r.URL.Scheme != "http" {
			return "", 0, errors.New("only http:// URLs can be proxied directly; use CONNECT for https")
		}
		if r.URL.User != nil {
			return "", 0, errors.New("credentials in URL not allowed")
		}
		hp = r.URL.Host
		if r.URL.Port() == "" {
			hp = net.JoinHostPort(r.URL.Hostname(), "80")
		}
	default:
		return "", 0, errors.New("not a proxy request")
	}
	h, ps, err := net.SplitHostPort(hp)
	if err != nil {
		return "", 0, errors.New("invalid target")
	}
	port, err = strconv.Atoi(ps)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, errors.New("invalid port")
	}
	if host = NormalizeHost(h); host == "" {
		return "", 0, errors.New("invalid host")
	}
	return host, port, nil
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.init()
	g, err := p.grant(r)
	if err != nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="harness-egress"`)
		http.Error(w, "harness egress: "+err.Error(), http.StatusProxyAuthRequired)
		return
	}
	host, port, err := target(r)
	if err != nil {
		http.Error(w, "harness egress: "+err.Error(), http.StatusBadRequest)
		return
	}
	d := Decision{Grant: g, Host: host, Port: port, Remote: r.RemoteAddr}
	if d.Reason = p.check(g, host, port); d.Reason != "" {
		p.audit(d, g.Exp)
		http.Error(w, fmt.Sprintf("harness egress: %s:%d blocked: %s", host, port, d.Reason), http.StatusForbidden)
		return
	}
	d.Allowed = true
	p.audit(d, g.Exp)
	if !p.acquire(g.ID) {
		http.Error(w, "harness egress: too many connections", http.StatusTooManyRequests)
		return
	}
	defer p.release(g.ID)
	// Nothing outlives the grant.
	ctx, cancel := context.WithDeadline(r.Context(), time.Unix(g.Exp, 0))
	defer cancel()
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if r.Method != http.MethodConnect {
		r = r.WithContext(ctx)
		// Forward to the normalized host that was checked; omit the default
		// port so the Host header stays conventional.
		r.URL.Host = addr
		if port == 80 {
			r.URL.Host = strings.TrimSuffix(addr, ":80")
		}
		p.rp.ServeHTTP(w, r)
		return
	}
	p.tunnel(ctx, w, addr)
}

func (p *Proxy) tunnel(ctx context.Context, w http.ResponseWriter, addr string) {
	up, err := p.dialChecked(ctx, "tcp", addr)
	if err != nil {
		http.Error(w, "harness egress: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer up.Close()
	rc := http.NewResponseController(w)
	down, buf, err := rc.Hijack()
	if err != nil {
		http.Error(w, "harness egress: tunnel unsupported", http.StatusInternalServerError)
		return
	}
	defer down.Close()
	if _, err := down.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { up.Close(); down.Close() })
	defer stop()
	done := make(chan struct{}, 2)
	go func() { copyIdle(up, buf, down); done <- struct{}{} }()
	go func() { copyIdle(down, up, up); done <- struct{}{} }()
	<-done
	// One side finished; give the other a moment to drain, then close.
	select {
	case <-done:
	case <-time.After(halfCloseGrace):
	}
}

// copyIdle copies src to dst, closing both directions when src has been
// idle for idleTimeout.
func copyIdle(dst net.Conn, src io.Reader, deadline net.Conn) {
	b := make([]byte, 32<<10)
	for {
		_ = deadline.SetReadDeadline(time.Now().Add(idleTimeout))
		n, err := src.Read(b)
		if n > 0 {
			if _, werr := dst.Write(b[:n]); werr != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	} else {
		_ = dst.Close()
	}
}
