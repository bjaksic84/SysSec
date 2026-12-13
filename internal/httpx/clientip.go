package httpx

import (
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// ClientIP returns the address of the client behind r (spec section 7,
// D-053). X-Forwarded-For counts only when the direct peer is in trusted
// (GLAS_TRUSTED_PROXIES). The header is then read from the right, and the
// first address that isn't a trusted proxy is the client: entries further
// left were written by the client itself and prove nothing.
//
// The result is for rate-limit keys only, as an HMAC. Never log or store it.
// It is the invalid Addr when the peer address doesn't parse.
func ClientIP(r *http.Request, trusted []netip.Prefix) netip.Addr {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	addr := peer.Addr().Unmap()
	if !isTrusted(addr, trusted) {
		return addr
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for _, hop := range slices.Backward(hops) {
		next, err := netip.ParseAddr(strings.TrimSpace(hop))
		if err != nil {
			return addr // a malformed entry: the last trusted hop is all we know
		}
		addr = next.Unmap()
		if !isTrusted(addr, trusted) {
			return addr
		}
	}
	return addr
}

func isTrusted(a netip.Addr, trusted []netip.Prefix) bool {
	return slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(a) })
}

// IPKey is the rate-limit value for a client address: the address for IPv4,
// its /64 for IPv6, since one host usually holds a whole /64 (D-053). It's
// hashed by the limiter and never logged or stored as is. Auth's login
// and logout limits and the participant limits use it.
func IPKey(ip netip.Addr) string {
	if !ip.IsValid() {
		return "unknown"
	}
	ip = ip.Unmap()
	if ip.Is4() {
		return ip.String()
	}
	p, _ := ip.Prefix(64) // a valid IPv6 address always has a /64
	return p.String()
}
