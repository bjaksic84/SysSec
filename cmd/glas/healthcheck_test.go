package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLivezURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		addr, want string
	}{
		{":8081", "http://127.0.0.1:8081/livez"},
		{"0.0.0.0:9000", "http://127.0.0.1:9000/livez"},
		{"[::]:8081", "http://127.0.0.1:8081/livez"},
		{"127.0.0.1:8081", "http://127.0.0.1:8081/livez"},
		{"[::1]:8081", "http://[::1]:8081/livez"},
		{"10.0.0.5:8081", "http://10.0.0.5:8081/livez"},
	}
	for _, tt := range tests {
		got, err := livezURL(tt.addr)
		if err != nil || got != tt.want {
			t.Errorf("livezURL(%q) = %q, %v; want %q", tt.addr, got, err, tt.want)
		}
	}
}

// opsServer starts a test server whose /livez runs handler, and returns the
// value GLAS_OPS_ADDR needs to reach it.
func opsServer(t *testing.T, handler http.HandlerFunc) (opsAddr string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /livez", handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func TestHealthcheck(t *testing.T) {
	t.Parallel()
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	unavailable := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }

	closed := httptest.NewServer(http.NotFoundHandler())
	noListener := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()

	tests := []struct {
		name       string
		opsAddr    string
		wantCode   int
		wantStderr string
	}{
		{"healthy", opsServer(t, ok), 0, ""},
		{"503", opsServer(t, unavailable), 1, "503"},
		{"no listener", noListener, 1, "glas healthcheck:"},
		{"invalid GLAS_OPS_ADDR", "8081", 1, "GLAS_OPS_ADDR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := func(k string) (string, bool) {
				if k == "GLAS_OPS_ADDR" {
					return tt.opsAddr, true
				}
				return "", false
			}
			var stdout, stderr bytes.Buffer
			code := run([]string{"healthcheck"}, &stdout, &stderr, env)
			if code != tt.wantCode {
				t.Errorf("exit code %d, want %d; stderr: %s", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr does not contain %q: %s", tt.wantStderr, stderr.String())
			}
		})
	}
}

func TestHealthcheckTimeoutFitsDockerTimeout(t *testing.T) {
	t.Parallel()
	// The image's HEALTHCHECK uses --timeout=2s (spec section 11).
	if healthcheckTimeout >= 2*time.Second {
		t.Errorf("healthcheckTimeout = %v, want under the 2 s Docker HEALTHCHECK timeout", healthcheckTimeout)
	}
}

func TestProbeTimesOut(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	hang := func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}
	addr := opsServer(t, hang)
	t.Cleanup(func() { close(release) }) // runs before the server closes

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := probe(ctx, "http://"+addr+"/livez")
	if err == nil {
		t.Fatal("probe of a hanging /livez succeeded")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("probe took %v, want it to stop at the context deadline", elapsed)
	}
}

func TestProbeDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	addr := opsServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	if err := probe(t.Context(), "http://"+addr+"/livez"); err == nil {
		t.Error("probe accepted a redirect as healthy")
	}
}
