package httpx

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// contentSecurityPolicy is the policy from spec section 7. It allows no inline
// scripts or styles anywhere.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

// maxBodyBytes caps every request body (spec section 7).
const maxBodyBytes = 16 << 10

// appHandler wraps the app routes in the middleware, outermost first. The
// headers layer copies the request (WithContext), so it sits outside the
// logging layer, which must hold the same *http.Request the mux fills
// Pattern into.
func (s *Server) appHandler() http.Handler {
	var h http.Handler = s.mux
	h = limitBody(h)
	h = s.cop.Handler(h)
	h = s.recoverPanics(h)
	h = s.observe(h, slog.LevelInfo)
	return s.headers(h)
}

// opsHandler wraps the ops routes. Probes and scrapes are logged at debug
// level, so they don't drown the request log.
func (s *Server) opsHandler() http.Handler {
	var h http.Handler = s.opsMux
	h = limitBody(h)
	h = s.recoverPanics(h)
	h = s.observe(h, slog.LevelDebug)
	return s.headers(h)
}

type requestIDKey struct{}

// RequestID returns the ID of the request ctx belongs to, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// validRequestID accepts IDs that can't inject anything into a log line or a
// header: 1 to 128 of A-Z, a-z, 0-9, '.', '_' and '-'.
func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range []byte(id) {
		ok := c == '.' || c == '_' || c == '-' ||
			(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// headers sets the security, version and request ID headers before the
// handler runs, so every response carries them, errors included. HSTS is
// left to the proxy, which sets it only on a real domain.
func (s *Server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			id = rand.Text()
		}
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Glas-Version", s.opts.Version.Version)
		h.Set("X-Glas-Host", s.opts.Hostname)
		h.Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// observe writes the access log line and the HTTP metrics. It logs the route
// pattern, never the raw path or query, and no IP address, user agent or
// cookie (spec section 8). It records in a deferred call, so a request
// aborted by a panic is still counted, as a 500.
func (s *Server) observe(next http.Handler, level slog.Level) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			status := sw.status()
			v := recover()
			if v != nil {
				status = http.StatusInternalServerError
			}
			elapsed := time.Since(start)
			route, method := s.routeLabel(r.Pattern), methodLabel(r.Method)
			s.opts.Metrics.HTTPRequests.WithLabelValues(route, method, strconv.Itoa(status)).Inc()
			s.opts.Metrics.HTTPDuration.WithLabelValues(route, method).Observe(elapsed.Seconds())
			s.opts.Logger.LogAttrs(r.Context(), level, "request",
				slog.String("request_id", RequestID(r.Context())),
				slog.String("route", route),
				slog.String("method", method),
				slog.Int("status", status),
				slog.Int64("duration_ms", elapsed.Milliseconds()),
			)
			if v != nil {
				panic(v) // http.ErrAbortHandler: net/http closes the connection
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

// routeLabel turns a registered pattern such as "GET /r/{code}" into
// "/r/{code}", so labels stay bounded. Anything else, including the raw path
// the mux reports for a CONNECT redirect, becomes "unmatched".
func (s *Server) routeLabel(pattern string) string {
	if _, ok := s.patterns.Load(pattern); !ok {
		return "unmatched"
	}
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		return pattern[i+1:]
	}
	return pattern
}

// methodLabel keeps clients from inventing label values.
func methodLabel(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return m
	}
	return "other"
}

// recoverPanics turns a panic into a logged 500, so a bug in one handler
// never takes the connection down without a trace. If the response had
// already started, a 500 can't replace it, so the connection is aborted and
// the client sees a broken response rather than a corrupted clean one.
func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler { //nolint:errorlint // recover returns the panic value itself, never a wrapped error.
				panic(v)
			}
			s.opts.Logger.ErrorContext(r.Context(), "panic",
				slog.String("request_id", RequestID(r.Context())),
				slog.String("route", s.routeLabel(r.Pattern)),
				slog.String("panic", fmt.Sprint(v)),
				slog.String("stack", string(debug.Stack())),
			)
			if sw, ok := w.(*statusWriter); ok && sw.code != 0 {
				panic(http.ErrAbortHandler)
			}
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}()
		next.ServeHTTP(w, r)
	})
}

// limitBody caps the request body; reading past the cap returns
// *http.MaxBytesError, which handlers answer with 413.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next.ServeHTTP(w, r)
	})
}

// statusWriter records the status code. Unwrap lets http.ResponseController
// reach the real writer.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 && code >= 200 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) status() int {
	if w.code == 0 {
		return http.StatusOK
	}
	return w.code
}
