// Package egress lets sandboxed commands reach an allowlist of hosts.
//
// Sandboxes in proxy mode sit on a network with no route out. Their only
// way out is an HTTP proxy run by the harness server, reached through
// HTTP_PROXY/HTTPS_PROXY. Each command gets a short-lived grant (a signed
// token in the proxy URL) naming its session, its user and, when a project
// narrows the admin list, the hosts it may reach. The proxy checks every
// CONNECT and plain-HTTP request against both lists and the allowed ports,
// resolves names itself and dials only public addresses, and audits each
// distinct host a command tried.
package egress

import (
	"fmt"
	"net/netip"
	"strings"
)

// ValidPattern reports whether p is a usable host pattern: a lower-case
// host name, an IP literal, or "*." followed by a host name with at least
// one dot (so "*.com" is refused).
func ValidPattern(p string) error {
	if p != strings.ToLower(p) || strings.TrimSpace(p) != p {
		return fmt.Errorf("host pattern %q must be lower case without spaces", p)
	}
	if _, err := netip.ParseAddr(p); err == nil {
		return nil
	}
	name, wild := strings.CutPrefix(p, "*.")
	if !validName(name) {
		return fmt.Errorf("invalid host pattern %q", p)
	}
	if wild && !strings.Contains(name, ".") {
		return fmt.Errorf("host pattern %q is too broad", p)
	}
	return nil
}

func validName(s string) bool {
	if s == "" || len(s) > 253 || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// NormalizeHost lower-cases host and drops one trailing dot. It returns ""
// if host is neither a valid name nor an IP literal.
func NormalizeHost(host string) string {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if a, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		if a.Zone() != "" {
			return ""
		}
		return a.String()
	}
	if !validName(h) {
		return ""
	}
	return h
}

// Match reports whether host (already normalized) matches any pattern.
// "*.example.com" matches subdomains of example.com, not example.com itself.
func Match(host string, patterns []string) bool {
	for _, p := range patterns {
		if suffix, ok := strings.CutPrefix(p, "*"); ok {
			if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
				return true
			}
		} else if host == p {
			return true
		}
	}
	return false
}

// Covered reports whether every host p can match is also matched by admin,
// i.e. whether a project may use p to narrow the admin list.
func Covered(p string, admin []string) bool {
	if suffix, ok := strings.CutPrefix(p, "*"); ok {
		for _, a := range admin {
			if as, ok := strings.CutPrefix(a, "*"); ok && strings.HasSuffix(suffix, as) {
				return true
			}
		}
		return false
	}
	return Match(p, admin)
}

// PublicIP reports whether ip is a globally routable unicast address.
// Loopback, private, link-local (cloud metadata), CGNAT, multicast and
// other special ranges are refused.
func PublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() || !ip.IsValid() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 can map to private v4
	netip.MustParsePrefix("fc00::/7"),
}
