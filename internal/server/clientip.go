package server

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// DefaultTrustedProxies is the ez standard default: any private or loopback
// peer is a reverse proxy, so ezllm works behind a proxy on the same Docker
// network or LAN with nothing set.
const DefaultTrustedProxies = "private"

// privateProxies is what "private" expands to.
var privateProxies = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
}

// ResolveTrustedProxies picks the setting: EZLLM_TRUSTED_PROXIES (ezllm's own
// prefix) wins over TRUSTED_PROXIES (the ez-series name); with neither set
// the default is "private". It returns the parsed list and the effective
// value, for the startup log.
func ResolveTrustedProxies(ezllmValue, genericValue string) ([]netip.Prefix, string, error) {
	v := strings.TrimSpace(ezllmValue)
	if v == "" {
		v = strings.TrimSpace(genericValue)
	}
	if v == "" {
		v = DefaultTrustedProxies
	}
	p, err := ParseTrustedProxies(v)
	return p, v, err
}

// LogTrustedProxies states the effective setting once at startup (info), so
// nobody is surprised which peers may set the caller address.
func LogTrustedProxies(log *slog.Logger, setting string) {
	log.Info("client IP: X-Forwarded-For is read from trusted proxies only", "trusted_proxies", setting)
}

// ParseTrustedProxies reads a comma-separated list of IPs, CIDRs and the
// keyword "private" (e.g. "private, 203.0.113.10"). "none" alone means no
// proxies, so forwarding headers are never believed; an empty string means the
// same. A malformed entry is an error: a typo silently trusting nothing (or
// everything) is worse than a failed boot.
func ParseTrustedProxies(s string) ([]netip.Prefix, error) {
	if strings.EqualFold(strings.TrimSpace(s), "none") {
		return nil, nil
	}
	var out []netip.Prefix
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		switch {
		case f == "":
			continue
		case strings.EqualFold(f, "private"):
			out = append(out, privateProxies...)
			continue
		case strings.EqualFold(f, "none"):
			return nil, fmt.Errorf("trusted proxy %q: none must be the only value", f)
		case strings.Contains(f, "/"):
			p, err := netip.ParsePrefix(f)
			if err != nil {
				return nil, fmt.Errorf("trusted proxy %q: %w", f, err)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q: %w", f, err)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

func (s *Server) isTrustedProxy(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range s.trustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// peerIP is the socket peer address, unforgeable by request headers. The
// sign-in limiter ALSO keys on it (see loginIdentity): sourceIP can be
// rotated at will by any trusted-proxy peer via X-Forwarded-For, and the
// default trusted set is every private address.
func (s *Server) peerIP(r *http.Request) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	if pa, err := netip.ParseAddr(peer); err == nil {
		return pa.Unmap().String()
	}
	return peer
}

// peerIsTrusted reports whether the socket peer is a configured reverse
// proxy — the gate for believing X-Forwarded-Proto (cookie Secure), which
// unlike X-Forwarded-For was previously honored from ANY peer.
func (s *Server) peerIsTrusted(r *http.Request) bool {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	pa, err := netip.ParseAddr(peer)
	return err == nil && s.isTrustedProxy(pa)
}

// sourceIP is the caller address: attribution for the ledger's calls.ip (the
// sign-in limiter keys on loginIdentity, which ANDs this with the socket
// peer). X-Forwarded-For is believed ONLY when the socket peer is
// a trusted proxy; then it is walked right to left past trusted hops and the
// first untrusted address is the client (the leftmost entries are whatever
// the client sent). When every hop is trusted, the leftmost is the client (a
// LAN caller behind a LAN proxy). X-Real-IP is never read: a proxy that does
// not set it passes the client's own value through. Without a trusted peer it
// is the socket peer, so a client cannot pick its address by inventing headers.
//
// It is for rate limits and attribution only, never for an allow decision.
func (s *Server) sourceIP(r *http.Request) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	pa, err := netip.ParseAddr(peer)
	if err != nil {
		return peer
	}
	peer = pa.Unmap().String()
	if !s.isTrustedProxy(pa) {
		return peer
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	leftmost := ""
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			// A malformed hop: stop rather than skip, or a junk entry would
			// let the walk reach client-controlled addresses.
			return peer
		}
		if !s.isTrustedProxy(a) {
			return a.Unmap().String()
		}
		leftmost = a.Unmap().String()
	}
	if leftmost != "" {
		return leftmost
	}
	return peer
}
