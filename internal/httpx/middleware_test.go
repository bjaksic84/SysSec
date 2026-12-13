package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// The policy exactly as spec section 7 gives it.
const wantCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func crossSitePost(path string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("a=1"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	return r
}

func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.Handle("GET /ok", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	s.Handle("GET /panic", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	s.Handle("POST /form", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	app, ops := s.appHandler(), s.opsHandler()

	tests := []struct {
		name       string
		handler    http.Handler
		req        *http.Request
		wantStatus int
	}{
		{"200", app, httptest.NewRequest(http.MethodGet, "/ok", nil), http.StatusOK},
		{"/version", app, httptest.NewRequest(http.MethodGet, "/version", nil), http.StatusOK},
		{"404", app, httptest.NewRequest(http.MethodGet, "/nope", nil), http.StatusNotFound},
		{"405", app, httptest.NewRequest(http.MethodDelete, "/ok", nil), http.StatusMethodNotAllowed},
		{"403 cross-origin", app, crossSitePost("/form"), http.StatusForbidden},
		{"500 from a panic", app, httptest.NewRequest(http.MethodGet, "/panic", nil), http.StatusInternalServerError},
		{"ops /livez", ops, httptest.NewRequest(http.MethodGet, "/livez", nil), http.StatusOK},
		{"ops 404", ops, httptest.NewRequest(http.MethodGet, "/nope", nil), http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			tt.handler.ServeHTTP(rec, tt.req)
			if rec.Code != tt.wantStatus {
				t.Errorf("status %d, want %d", rec.Code, tt.wantStatus)
			}
			// Result().Header is what was sent: the snapshot taken when the
			// status line went out. rec.Header() would also show headers set
			// too late to reach the client.
			sent := rec.Result().Header
			want := map[string]string{
				"Content-Security-Policy": wantCSP,
				"X-Content-Type-Options":  "nosniff",
				"Referrer-Policy":         "same-origin",
				"X-Glas-Version":          "1.2.3",
				"X-Glas-Host":             "glas-test-1",
			}
			for k, v := range want {
				if got := sent.Get(k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
			if sent.Get("X-Request-ID") == "" {
				t.Error("X-Request-ID is missing")
			}
			if sent.Get("Strict-Transport-Security") != "" {
				t.Error("HSTS is set; only the proxy sets it, on a real domain")
			}
		})
	}
}

func TestRequestID(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	app := s.appHandler()
	generated := regexp.MustCompile(`^[A-Za-z0-9._-]{16,128}$`)
	tests := []struct {
		name, sent string
		keep       bool
	}{
		{"valid, from the proxy", "7f1c2a9e-4b3d.req_1", true},
		{"128 characters", strings.Repeat("a", 128), true},
		{"none", "", false},
		{"too long", strings.Repeat("a", 129), false},
		{"spaces", "id with spaces", false},
		{"log injection", "abc\ninjected", false},
	}
	seen := map[string]bool{}
	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodGet, "/version", nil)
		if tt.sent != "" {
			req.Header["X-Request-Id"] = []string{tt.sent}
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		got := rec.Result().Header.Get("X-Request-ID")
		switch {
		case tt.keep && got != tt.sent:
			t.Errorf("%s: X-Request-ID = %q, want the one sent", tt.name, got)
		case !tt.keep && (got == tt.sent || !generated.MatchString(got)):
			t.Errorf("%s: X-Request-ID = %q, want a newly generated ID", tt.name, got)
		}
		if seen[got] {
			t.Errorf("%s: X-Request-ID %q repeats", tt.name, got)
		}
		seen[got] = true
	}
}

func TestCrossOriginProtection(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.Handle("POST /form", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	app := s.appHandler()
	tests := []struct {
		name       string
		header     map[string]string
		host       string
		wantStatus int
	}{
		{"same-origin browser request", map[string]string{"Sec-Fetch-Site": "same-origin"}, "", http.StatusNoContent},
		{"cross-site browser request", map[string]string{"Sec-Fetch-Site": "cross-site"}, "", http.StatusForbidden},
		{"no browser headers (curl)", nil, "", http.StatusNoContent},
		{"public URL as origin behind a proxy", map[string]string{"Origin": "https://glas.example.org"}, "glas-svc:8080", http.StatusNoContent},
		{"foreign origin", map[string]string{"Origin": "https://evil.example"}, "glas-svc:8080", http.StatusForbidden},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodPost, "/form", strings.NewReader("a=1"))
		for k, v := range tt.header {
			req.Header.Set(k, v)
		}
		if tt.host != "" {
			req.Host = tt.host
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != tt.wantStatus {
			t.Errorf("%s: status %d, want %d", tt.name, rec.Code, tt.wantStatus)
		}
	}
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.Handle("POST /form", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	app := s.appHandler()
	for _, tt := range []struct {
		size       int
		wantStatus int
	}{
		{16 << 10, http.StatusNoContent},
		{16<<10 + 1, http.StatusRequestEntityTooLarge},
	} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/form", strings.NewReader(strings.Repeat("x", tt.size))))
		if rec.Code != tt.wantStatus {
			t.Errorf("%d-byte body: status %d, want %d", tt.size, rec.Code, tt.wantStatus)
		}
	}
}

func TestAccessLog(t *testing.T) {
	t.Parallel()
	s, logs := newServer(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/version?code=QSECRET", nil)
	req.Header.Set("Cookie", "__Host-glas_session=COOKIESECRET")
	req.Header.Set("X-Request-ID", "req-42")
	req.RemoteAddr = "203.0.113.7:51234"
	s.appHandler().ServeHTTP(httptest.NewRecorder(), req)

	var line map[string]any
	for _, l := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(l, `"msg":"request"`) {
			if err := json.Unmarshal([]byte(l), &line); err != nil {
				t.Fatal(err)
			}
		}
	}
	if line == nil {
		t.Fatalf("no request log line in:\n%s", logs.String())
	}
	want := map[string]any{"request_id": "req-42", "route": "/version", "method": "GET", "status": 200.0, "level": "INFO"}
	for k, v := range want {
		if line[k] != v {
			t.Errorf("log %s = %v, want %v", k, line[k], v)
		}
	}
	if _, ok := line["duration_ms"]; !ok {
		t.Error("log line has no duration_ms")
	}
	for _, leak := range []string{"QSECRET", "COOKIESECRET", "203.0.113.7", "?code"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("logs contain %q:\n%s", leak, logs.String())
		}
	}
}

func TestHTTPMetrics(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.Handle("GET /r/{code}", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	app := s.appHandler()
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/r/ABC234", nil),
		httptest.NewRequest(http.MethodGet, "/r/XYZ789", nil),
		httptest.NewRequest(http.MethodGet, "/no/such/page", nil),
		httptest.NewRequest("BREW", "/r/ABC234", nil),
	} {
		app.ServeHTTP(httptest.NewRecorder(), req)
	}
	rec := httptest.NewRecorder()
	s.opsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	out := rec.Body.String()
	for _, want := range []string{
		`glas_http_requests_total{code="200",method="GET",route="/r/{code}"} 2`,
		`glas_http_requests_total{code="404",method="GET",route="unmatched"} 1`,
		`glas_http_requests_total{code="405",method="other",route="unmatched"} 1`,
		`glas_http_request_duration_seconds_count{method="GET",route="/r/{code}"} 2`,
		`glas_build_info{accent="#2563eb",commit="abc123",version="1.2.3"} 1`,
		`glas_draining 0`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("/metrics has no line %q", want)
		}
	}
	if strings.Contains(out, "ABC234") {
		t.Error("/metrics labels contain a raw path")
	}
}

func TestOpsRoutesAreNotOnTheAppPort(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	app := s.appHandler()
	for _, path := range []string{"/livez", "/readyz", "/metrics"} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("app %s: status %d, want 404", path, rec.Code)
		}
	}
}

func TestVersionEndpoint(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	rec := httptest.NewRecorder()
	s.appHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/version", nil))
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode /version: %v: %s", err, rec.Body.String())
	}
	want := map[string]string{"version": "1.2.3", "commit": "abc123", "accent": "#2563eb", "host": "glas-test-1"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("/version %s = %q, want %q", k, got[k], v)
		}
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
}

// For a CONNECT request that needs a trailing-slash redirect, the mux sets
// r.Pattern to the request's own path (net/http's findHandler returns u.Path),
// so a client could invent label values. Only registered patterns become
// labels.
func TestRedirectsDoNotLeakPathsIntoLabels(t *testing.T) {
	t.Parallel()
	s, logs := newServer(t, nil)
	s.Handle("/files/{name}/", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	rec := httptest.NewRecorder()
	s.appHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodConnect, "/files/CLIENTCHOSEN", nil))
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status %d, want the mux's trailing-slash redirect", rec.Code)
	}
	m := httptest.NewRecorder()
	s.opsHandler().ServeHTTP(m, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, out := range []string{m.Body.String(), logs.String()} {
		if strings.Contains(out, "CLIENTCHOSEN") {
			t.Errorf("a raw path reached the labels or logs:\n%s", out)
		}
	}
}

// A panic after the response started can't become a clean 500: the
// connection is aborted instead, and the request still counts as a 500.
func TestPanicAfterTheFirstWriteAbortsTheResponse(t *testing.T) {
	t.Parallel()
	s, logs := newServer(t, nil)
	s.Handle("GET /half", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "partial")
		http.NewResponseController(w).Flush()
		panic("boom after write")
	}))
	srv := httptest.NewServer(s.appHandler())
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/half", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := testClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr == nil {
		t.Errorf("the response ended cleanly (%q); want it aborted", body)
	}
	if strings.Contains(string(body), "Internal Server Error") {
		t.Errorf("an error page was appended to a started response: %q", body)
	}
	rec := httptest.NewRecorder()
	s.opsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if want := `glas_http_requests_total{code="500",method="GET",route="/half"} 1`; !strings.Contains(rec.Body.String(), want+"\n") {
		t.Errorf("/metrics has no line %q", want)
	}
	if !strings.Contains(logs.String(), "boom after write") {
		t.Error("the panic was not logged")
	}
}

// net/http's own error log names the client's address; ours must not.
func TestServerErrorLogHasNoIPAddresses(t *testing.T) {
	t.Parallel()
	logs := &syncBuffer{}
	s, _ := newServer(t, func(o *Options) {
		o.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	})
	l := s.errorLog()
	l.Printf("http: panic serving 203.0.113.7:51234: boom")
	l.Printf("http: panic serving [2001:db8::1]:443: boom")
	for _, ip := range []string{"203.0.113.7", "2001:db8::1"} {
		if strings.Contains(logs.String(), ip) {
			t.Errorf("error log contains %s:\n%s", ip, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "http: panic serving") {
		t.Errorf("error log lost the message:\n%s", logs.String())
	}
}
