package security

import (
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
)

var defaultTrustedProxyCIDRs = []netip.Prefix{
	// loopback
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	// linklocal
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
	// uniquelocal / RFC1918 private
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

// DefaultTrustedProxyCIDRs returns a copy of the built-in trusted proxy CIDRs
// matching Fastify's TRUSTED_PROXIES = "loopback, linklocal, uniquelocal".
func DefaultTrustedProxyCIDRs() []netip.Prefix {
	out := make([]netip.Prefix, len(defaultTrustedProxyCIDRs))
	copy(out, defaultTrustedProxyCIDRs)
	return out
}

// ParseTrustedProxyCIDRs parses a comma-separated list of CIDRs or bare IP addresses.
// Unparseable entries are silently skipped.
func ParseTrustedProxyCIDRs(raw string) []netip.Prefix {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if pfx, err := netip.ParsePrefix(p); err == nil {
			out = append(out, pfx.Masked())
			continue
		}
		if addr, err := netip.ParseAddr(p); err == nil {
			addr = addr.Unmap()
			bits := 32
			if addr.Is6() {
				bits = 128
			}
			out = append(out, netip.PrefixFrom(addr, bits))
		}
	}
	return out
}

// TrustedProxiesFromEnv returns the built-in loopback/link-local/private ranges plus
// any additional CIDRs configured in TRUSTED_PROXY_CIDRS.
func TrustedProxiesFromEnv() []netip.Prefix {
	extra := ParseTrustedProxyCIDRs(os.Getenv("TRUSTED_PROXY_CIDRS"))
	if len(extra) == 0 {
		return defaultTrustedProxyCIDRs
	}
	combined := make([]netip.Prefix, 0, len(defaultTrustedProxyCIDRs)+len(extra))
	combined = append(combined, defaultTrustedProxyCIDRs...)
	combined = append(combined, extra...)
	return combined
}

// ClientIP resolves the effective client IP for r using loopback/link-local/private
// proxy trust (plus any CIDRs in TRUSTED_PROXY_CIDRS), walking X-Forwarded-For
// right-to-left and stopping at the first untrusted hop.
func ClientIP(r *http.Request) string {
	return ClientIPWithTrusted(r, TrustedProxiesFromEnv())
}

// ClientIPWithTrusted resolves the effective client IP using the provided trusted proxy CIDRs.
func ClientIPWithTrusted(r *http.Request, trusted []netip.Prefix) string {
	if r == nil {
		return ""
	}
	peerAddr, ok := parseAddrFromHostPort(r.RemoteAddr)
	if !ok {
		return strings.TrimSpace(r.RemoteAddr)
	}
	peerAddr = peerAddr.Unmap()
	if !isAddrInPrefixes(peerAddr, trusted) {
		return peerAddr.String()
	}

	xffHeaders := r.Header.Values("X-Forwarded-For")
	if len(xffHeaders) == 0 {
		return peerAddr.String()
	}

	var hops []string
	for _, hdr := range xffHeaders {
		for _, part := range strings.Split(hdr, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				hops = append(hops, trimmed)
			}
		}
	}
	if len(hops) == 0 {
		return peerAddr.String()
	}

	client := peerAddr.String()
	for i := len(hops) - 1; i >= 0; i-- {
		hopAddr, valid := parseAddrFromHostPort(hops[i])
		if !valid {
			return client
		}
		hopAddr = hopAddr.Unmap()
		client = hopAddr.String()
		if !isAddrInPrefixes(hopAddr, trusted) {
			return client
		}
	}
	return client
}

// RemotePeerIP returns the direct TCP peer IP from r.RemoteAddr (ignoring X-Forwarded-For).
func RemotePeerIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	addr, ok := parseAddrFromHostPort(r.RemoteAddr)
	if !ok {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return addr.Unmap().String()
}

// IsLoopbackIP reports whether ipStr parses as a loopback IPv4 (127.0.0.0/8) or IPv6 (::1) address.
func IsLoopbackIP(ipStr string) bool {
	addr, ok := parseAddrFromHostPort(ipStr)
	if !ok {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// IsLoopbackRequest reports whether the direct TCP peer (r.RemoteAddr, never X-Forwarded-For)
// is a loopback address.
func IsLoopbackRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	return IsLoopbackIP(r.RemoteAddr)
}

func parseAddrFromHostPort(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	// Try bare IP first (handles bare IPv6 like "::1" without brackets).
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.WithZone(""), true
	}
	host, _, err := net.SplitHostPort(s)
	if err != nil {
		// Strip brackets if someone passed "[::1]" without port.
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			if addr, err := netip.ParseAddr(s[1 : len(s)-1]); err == nil {
				return addr.WithZone(""), true
			}
		}
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.WithZone(""), true
}

func isAddrInPrefixes(addr netip.Addr, prefixes []netip.Prefix) bool {
	for _, pfx := range prefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}
