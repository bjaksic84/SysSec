package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type readyBody struct {
	Status  string            `json:"status"`
	Failing map[string]string `json:"failing"`
}

func readyz(t *testing.T, s *Server) (int, readyBody) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.opsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var body readyBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /readyz: %v: %s", err, rec.Body.String())
	}
	return rec.Code, body
}

func TestReadyzWithoutChecks(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	if code, body := readyz(t, s); code != http.StatusOK || body.Status != "ok" {
		t.Errorf("/readyz = %d %+v, want 200 ok", code, body)
	}
}

func TestReadyzReportsFailingChecks(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.AddReadyCheck("postgres", func(context.Context) error { return nil })
	s.AddReadyCheck("valkey", func(context.Context) error { return errors.New("connection refused") })
	code, body := readyz(t, s)
	if code != http.StatusServiceUnavailable || body.Status != "unavailable" {
		t.Errorf("/readyz = %d %q, want 503 unavailable", code, body.Status)
	}
	if body.Failing["valkey"] != "connection refused" || len(body.Failing) != 1 {
		t.Errorf("failing = %v, want only valkey", body.Failing)
	}
}

func TestReadyzTimesOutASlowCheck(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.ready.timeout = 50 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	// A check that ignores its context must not hold /readyz up, and a check
	// that already answered must not be reported as timed out.
	s.AddReadyCheck("postgres", func(context.Context) error { <-release; return nil })
	s.AddReadyCheck("valkey", func(context.Context) error { return nil })
	start := time.Now()
	code, body := readyz(t, s)
	if code != http.StatusServiceUnavailable || body.Failing["postgres"] == "" || len(body.Failing) != 1 {
		t.Errorf("/readyz = %d %+v, want 503 with only postgres failing", code, body)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("/readyz took %v", elapsed)
	}
}

func TestReadyzCachesResultsForASecond(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	s.ready.now = func() time.Time { return now }
	var runs atomic.Int32
	s.AddReadyCheck("postgres", func(context.Context) error { runs.Add(1); return nil })

	readyz(t, s)
	readyz(t, s)
	if n := runs.Load(); n != 1 {
		t.Errorf("check ran %d times within the cache window, want 1", n)
	}
	now = now.Add(1100 * time.Millisecond)
	readyz(t, s)
	if n := runs.Load(); n != 2 {
		t.Errorf("check ran %d times after the cache expired, want 2", n)
	}
}

func TestReadyzIsUnavailableAtOnceWhenDraining(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	readyz(t, s) // fill the cache with a pass
	s.draining.Store(true)
	code, body := readyz(t, s)
	if code != http.StatusServiceUnavailable || body.Failing["draining"] == "" {
		t.Errorf("/readyz while draining = %d %+v, want 503 with draining", code, body)
	}
}

func TestLivezNeverChecksDependencies(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.AddReadyCheck("postgres", func(context.Context) error { return errors.New("down") })
	s.draining.Store(true)
	rec := httptest.NewRecorder()
	s.opsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/livez = %d with a failing dependency while draining, want 200", rec.Code)
	}
}

func TestReadyzSurvivesAPanickingCheck(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.AddReadyCheck("postgres", func(context.Context) error { panic("nil pool") })
	code, body := readyz(t, s)
	if code != http.StatusServiceUnavailable || body.Failing["postgres"] == "" {
		t.Errorf("/readyz = %d %+v, want 503 with postgres failing", code, body)
	}
}

// A check that never returns must not get a new goroutine on every refresh.
func TestReadyzDoesNotRestartAHungCheck(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.ready.timeout = 30 * time.Millisecond
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	s.ready.now = func() time.Time { return now }
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var calls atomic.Int32
	s.AddReadyCheck("postgres", func(context.Context) error {
		calls.Add(1)
		<-release
		return nil
	})
	for range 3 {
		if code, _ := readyz(t, s); code != http.StatusServiceUnavailable {
			t.Errorf("/readyz = %d, want 503", code)
		}
		now = now.Add(2 * time.Second) // past the cache
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("the hung check was started %d times, want 1", n)
	}
}

func TestReadyzWithTwoChecksOfTheSameName(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.AddReadyCheck("db", func(context.Context) error { return nil })
	s.AddReadyCheck("db", func(context.Context) error {
		time.Sleep(20 * time.Millisecond)
		return errors.New("replica down")
	})
	if code, body := readyz(t, s); code != http.StatusServiceUnavailable || body.Failing["db"] != "replica down" {
		t.Errorf("/readyz = %d %+v, want 503 with db failing", code, body)
	}
}

// SIGTERM that arrives while a probe is running its checks still turns that
// probe's answer to 503.
func TestReadyzRechecksDrainingAfterTheChecks(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	s.AddReadyCheck("postgres", func(context.Context) error {
		s.draining.Store(true) // SIGTERM lands mid-probe
		return nil
	})
	if code, body := readyz(t, s); code != http.StatusServiceUnavailable || body.Failing["draining"] == "" {
		t.Errorf("/readyz = %d %+v, want 503 with draining", code, body)
	}
}
