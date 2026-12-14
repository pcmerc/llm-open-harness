package egress

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"
)

// Grant is what one sandboxed command may reach. It travels inside the
// proxy URL, signed with a key every replica shares, so any replica's proxy
// can check it.
type Grant struct {
	ID      string `json:"i"` // random, per command
	Session string `json:"s"` // for audit
	User    string `json:"u"` // for audit
	Exp     int64  `json:"e"` // unix seconds
	// Narrow means Hosts further limits the admin list (a project setting);
	// an empty Hosts then allows nothing.
	Narrow bool     `json:"n,omitempty"`
	Hosts  []string `json:"h,omitempty"`
}

// maxTokenBytes bounds what the proxy will try to decode.
const maxTokenBytes = 8 << 10

var (
	errBadToken = errors.New("invalid egress grant")
	errExpired  = errors.New("egress grant expired")
)

// DeriveKey turns the server's token pepper into the grant signing key, so
// the pepper itself is never used for two purposes.
func DeriveKey(pepper []byte) []byte {
	m := hmac.New(sha256.New, pepper)
	m.Write([]byte("llm-open-harness egress grant v1"))
	return m.Sum(nil)
}

func sign(key, payload []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(payload)
	return m.Sum(nil)
}

// Seal returns the signed token for g.
func Seal(key []byte, g Grant) (string, error) {
	payload, err := json.Marshal(g)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString(payload) + "." + enc.EncodeToString(sign(key, payload)), nil
}

// Open verifies tok and returns its grant.
func Open(key []byte, tok string, now time.Time) (Grant, error) {
	var g Grant
	if len(tok) > maxTokenBytes {
		return g, errBadToken
	}
	p, s, ok := strings.Cut(tok, ".")
	if !ok {
		return g, errBadToken
	}
	enc := base64.RawURLEncoding
	payload, err1 := enc.DecodeString(p)
	mac, err2 := enc.DecodeString(s)
	if err1 != nil || err2 != nil || !hmac.Equal(mac, sign(key, payload)) {
		return g, errBadToken
	}
	if err := json.Unmarshal(payload, &g); err != nil || g.ID == "" {
		return Grant{}, errBadToken
	}
	if now.Unix() >= g.Exp {
		return Grant{}, errExpired
	}
	return g, nil
}

// Issuer hands out proxy URLs for sandboxed commands.
type Issuer struct {
	Key     []byte
	Address string // host:port the sandbox uses to reach the proxy
	// Resolve looks the proxy host up on the server and puts the IP in the
	// URL, so the sandbox needs no DNS (Kubernetes: no egress to kube-dns).
	Resolve bool
}

// ProxyURL returns http://harness:<grant>@address for a command that may
// run for ttl. hosts == nil means the admin list; otherwise it narrows it
// (an empty, non-nil list allows nothing).
func (i *Issuer) ProxyURL(session, user string, hosts []string, ttl time.Duration) (string, error) {
	id := make([]byte, 12)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	g := Grant{ID: hex.EncodeToString(id), Session: session, User: user,
		Exp: time.Now().Add(ttl).Unix(), Narrow: hosts != nil, Hosts: hosts}
	tok, err := Seal(i.Key, g)
	if err != nil {
		return "", err
	}
	addr := i.Address
	if i.Resolve {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return "", err
		}
		if ips, err := net.LookupHost(host); err == nil && len(ips) > 0 {
			addr = net.JoinHostPort(ips[0], port)
		} else if err != nil {
			return "", err
		}
	}
	u := url.URL{Scheme: "http", User: url.UserPassword("harness", tok), Host: addr}
	return u.String(), nil
}
