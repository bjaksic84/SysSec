package auth

import (
	"net/url"
	"testing"
)

// Q12: Safari drops Secure cookies set by http://localhost, so sign-in looped
// back to /login. Only a loopback http:// public URL gets plain cookies; any
// https URL, or any other host, keeps __Host- and Secure (D-058).
func TestPlainCookies(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]bool{
		"http://localhost:8080":        true,
		"http://127.0.0.1:8080":        true,
		"http://[::1]:8080":            true,
		"https://localhost:8443":       false,
		"https://glas.example.org":     false,
		"http://glas.example.org":      false,
		"http://192.168.1.20:8080":     false,
		"http://localhost.example.org": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := PlainCookies(u); got != want {
			t.Errorf("PlainCookies(%s) = %v, want %v", raw, got, want)
		}
	}
}
