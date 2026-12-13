package httpx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Readiness timing from spec section 6.
const (
	readyCheckTimeout = 500 * time.Millisecond
	readyCacheTTL     = time.Second
)

// AddReadyCheck registers a dependency check for /readyz. Every check runs
// with a 500 ms timeout, and the results are cached for 1 s. A check that
// panics counts as failing; one that hasn't returned since an earlier probe
// isn't started again and counts as failing. The error text appears in the
// /readyz body, so it must not contain a secret. Liveness never runs these
// checks.
func (s *Server) AddReadyCheck(name string, check func(context.Context) error) {
	s.ready.add(name, check)
}

func handleLivez(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("ok\n"))
}

// handleReadyz answers 503 at once while draining. Otherwise it reports the
// cached dependency checks.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	failing := map[string]string{}
	if s.draining.Load() {
		failing["draining"] = "shutting down"
	} else {
		for name, msg := range s.ready.result(r.Context()) {
			failing[name] = msg
		}
		// SIGTERM may have arrived while the checks ran.
		if s.draining.Load() {
			failing["draining"] = "shutting down"
		}
	}
	if len(failing) > 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "failing": failing})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	v := s.opts.Version
	writeJSON(w, http.StatusOK, map[string]string{
		"version": v.Version,
		"commit":  v.Commit,
		"accent":  v.Accent,
		"host":    s.opts.Hostname,
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type readyCheck struct {
	name    string
	check   func(context.Context) error
	running atomic.Bool // a call from an earlier probe hasn't returned yet
}

// readiness runs the dependency checks and caches what they found.
type readiness struct {
	timeout time.Duration
	now     func() time.Time

	mu       sync.Mutex
	checks   []*readyCheck
	cachedAt time.Time
	failing  map[string]string
}

func newReadiness() *readiness {
	return &readiness{timeout: readyCheckTimeout, now: time.Now}
}

func (r *readiness) add(name string, check func(context.Context) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks = append(r.checks, &readyCheck{name: name, check: check})
	r.cachedAt = time.Time{}
}

// result returns the failing checks, running them again when the cache is
// older than readyCacheTTL. Holding the lock while they run means concurrent
// probes share one round of checks.
func (r *readiness) result(ctx context.Context) map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.cachedAt.IsZero() && r.now().Sub(r.cachedAt) < readyCacheTTL {
		return r.failing
	}
	// A probe that hangs up must not leave a failure in the cache.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.timeout)
	defer cancel()

	type outcome struct {
		i   int
		err error
	}
	results := make(chan outcome, len(r.checks)) // buffered: late checks never block
	failing := map[string]string{}
	pending := map[int]bool{}
	for i, c := range r.checks {
		if !c.running.CompareAndSwap(false, true) {
			failing[c.name] = "still running from an earlier probe"
			continue
		}
		pending[i] = true
		go func() {
			err := runCheck(ctx, c.check)
			// Cleared before the result is sent, so a probe right after this
			// one never finds the check "still running" (the flake STATUS
			// recorded in S3a).
			c.running.Store(false)
			results <- outcome{i, err}
		}()
	}
	for len(pending) > 0 {
		select {
		case o := <-results:
			delete(pending, o.i)
			if o.err != nil {
				failing[r.checks[o.i].name] = o.err.Error()
			}
		case <-ctx.Done():
			// Checks that ignore their context are reported and left running.
			for i := range pending {
				failing[r.checks[i].name] = "no answer within " + r.timeout.String()
			}
			pending = nil
		}
	}
	r.cachedAt, r.failing = r.now(), failing
	return failing
}

// runCheck runs one check and turns a panic into a failure.
func runCheck(ctx context.Context, check func(context.Context) error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("check panicked: %v", v)
		}
	}()
	return check(ctx)
}
