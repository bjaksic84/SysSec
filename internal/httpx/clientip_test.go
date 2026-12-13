package httpx

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

// Spec section 7: X-Forwarded-For counts only when the direct peer is a
// trusted proxy; then the rightmost address that isn't a trusted proxy is the
// client (D-053).
func TestClientIP(t *testing.T) {
	t.Parallel()
	loopback := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}
	chain := append([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, loopback...)
	tests := []struct {
		name    string
		peer    string
		xff     []string
		trusted []netip.Prefix
		want    string
	}{
		{"no proxy", "203.0.113.7:51234", nil, loopback, "203.0.113.7"},
		{"untrusted peer can't claim an address", "203.0.113.7:51234", []string{"198.51.100.9"}, loopback, "203.0.113.7"},
		{"trusted proxy", "127.0.0.1:40000", []string{"198.51.100.9"}, loopback, "198.51.100.9"},
		{"client-supplied entries left of the proxy's are ignored", "127.0.0.1:40000", []string{"6.6.6.6, 198.51.100.9"}, loopback, "198.51.100.9"},
		{"two trusted hops", "127.0.0.1:40000", []string{"198.51.100.9, 10.0.0.5"}, chain, "198.51.100.9"},
		{"several header lines", "127.0.0.1:40000", []string{"6.6.6.6", "198.51.100.9"}, loopback, "198.51.100.9"},
		{"every hop trusted", "127.0.0.1:40000", []string{"10.0.0.5"}, chain, "10.0.0.5"},
		{"IPv6", "[::1]:40000", []string{"2001:db8::1"}, loopback, "2001:db8::1"},
		{"IPv4-mapped peer", "[::ffff:127.0.0.1]:40000", []string{"198.51.100.9"}, loopback, "198.51.100.9"},
		{"malformed entry stops at the last trusted hop", "127.0.0.1:40000", []string{"nonsense"}, loopback, "127.0.0.1"},
		{"empty header", "127.0.0.1:40000", []string{""}, loopback, "127.0.0.1"},
		{"no trusted proxies", "127.0.0.1:40000", []string{"198.51.100.9"}, nil, "127.0.0.1"},
	}
	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tt.peer
		for _, v := range tt.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := ClientIP(r, tt.trusted); got.String() != tt.want {
			t.Errorf("%s: ClientIP() = %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestClientIPWithoutAPeer(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "not an address"
	if got := ClientIP(r, nil); got.IsValid() {
		t.Errorf("ClientIP() = %s, want the invalid Addr", got)
	}
}

// One IPv6 host usually holds a whole /64, so the rate-limit key is the /64;
// IPv4 addresses count one by one (S1b review, finding 4).
func TestIPKey(t *testing.T) {
	t.Parallel()
	key := func(s string) string { return IPKey(netip.MustParseAddr(s)) }
	if key("2001:db8::1") != key("2001:db8::ffff:abcd") {
		t.Error("two addresses in one IPv6 /64 have different keys")
	}
	if key("2001:db8::1") == key("2001:db8:0:1::1") {
		t.Error("two IPv6 /64s share a key")
	}
	if key("203.0.113.7") == key("203.0.113.8") {
		t.Error("two IPv4 addresses share a key")
	}
	if key("::ffff:203.0.113.7") != key("203.0.113.7") {
		t.Error("an IPv4-mapped address and its IPv4 address have different keys")
	}
	if IPKey(netip.Addr{}) != "unknown" {
		t.Errorf("IPKey(invalid) = %q, want unknown", IPKey(netip.Addr{}))
	}
}
