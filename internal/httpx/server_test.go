package httpx

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Acceptance (spec S0): on SIGTERM, /readyz turns 503 at once, the server
// keeps serving through the drain delay, and a request already in flight
// finishes before Serve returns.
func TestDrainKeepsServingAndFinishesRequestsInFlight(t *testing.T) {
	t.Parallel()
	// Long enough that a shared CI runner under -race can't miss the window.
	const delay = 1500 * time.Millisecond
	s, logs := newServer(t, func(o *Options) { o.DrainDelay = delay })
	started, release := make(chan struct{}), make(chan struct{})
	s.Handle("GET /slow", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	}))
	r := start(t, s)
	if status, _ := get(t, r.ops+"/readyz"); status != http.StatusOK {
		t.Fatalf("/readyz before the drain: %d, want 200", status)
	}

	type result struct {
		status int
		body   string
	}
	slow := make(chan result, 1)
	go func() {
		status, body := get(t, r.app+"/slow")
		slow <- result{status, body}
	}()
	<-started

	drainStart := time.Now()
	r.stop() // SIGTERM
	waitFor(t, delay*2/3, "/readyz to turn 503", func() bool {
		status, _ := get(t, r.ops+"/readyz")
		return status == http.StatusServiceUnavailable
	})
	if status, _ := get(t, r.ops+"/livez"); status != http.StatusOK {
		t.Errorf("/livez during the drain: %d, want 200", status)
	}
	if status, _ := get(t, r.app+"/version"); status != http.StatusOK {
		t.Errorf("new request during the drain delay: %d, want 200", status)
	}

	time.Sleep(time.Until(drainStart.Add(delay + 200*time.Millisecond))) // Shutdown now waits for /slow
	select {
	case <-r.finished:
		t.Fatalf("Serve returned (%v) while a request was still in flight", r.err)
	default:
	}
	close(release)
	got := <-slow
	if got.status != http.StatusOK || got.body != "done" {
		t.Errorf("request in flight: status %d, body %q; want 200 \"done\"", got.status, got.body)
	}
	select {
	case <-r.finished:
		if r.err != nil {
			t.Errorf("Serve: %v", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the last request finished")
	}
	if elapsed := time.Since(drainStart); elapsed < delay {
		t.Errorf("drain took %v, less than the %v delay", elapsed, delay)
	}
	if status, _ := get(t, r.app+"/version"); status != 0 {
		t.Errorf("app server still answers after the drain: %d", status)
	}
	for _, msg := range []string{`"msg":"draining"`, `"msg":"drained"`} {
		if !strings.Contains(logs.String(), msg) {
			t.Errorf("logs have no %s line", msg)
		}
	}
}

func TestShutdownTimeoutIsAnError(t *testing.T) {
	t.Parallel()
	s, logs := newServer(t, func(o *Options) { o.ShutdownTimeout = 200 * time.Millisecond })
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	s.Handle("GET /stuck", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	}))
	r := start(t, s)
	go func() { _, _ = get(t, r.app+"/stuck") }()
	<-started
	r.stop()
	select {
	case <-r.finished:
		if r.err == nil {
			t.Error("Serve returned nil although a request outlived the shutdown timeout")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not give up after the shutdown timeout")
	}
	if !strings.Contains(logs.String(), "shutdown timeout") {
		t.Errorf("no shutdown timeout in the logs:\n%s", logs.String())
	}
}

func TestRunFailsWhenThePortIsTaken(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	taken, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	s, _ := newServer(t, func(o *Options) { o.Addr = taken.Addr().String() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Run(ctx); err == nil {
		t.Error("Run succeeded on a port that is already in use")
	}
}

func TestNewRejectsIncompleteOptions(t *testing.T) {
	t.Parallel()
	s, _ := newServer(t, nil)
	opts := s.opts
	opts.Logger = nil
	if _, err := New(opts); err == nil {
		t.Error("New accepted options without a Logger")
	}
	opts = s.opts
	opts.PublicURL = nil
	if _, err := New(opts); err == nil {
		t.Error("New accepted options without a PublicURL")
	}
}

// If a listener dies while serving, the server drains instead of cutting the
// app's requests in flight, and Serve reports the failure.
func TestListenerFailureDrainsAndReportsTheError(t *testing.T) {
	t.Parallel()
	s, logs := newServer(t, nil)
	started, release := make(chan struct{}), make(chan struct{})
	s.Handle("GET /slow", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	}))
	var lc net.ListenConfig
	appLn, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	opsLn, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve(context.Background(), appLn, opsLn) }()

	slow := make(chan string, 1)
	go func() {
		_, body := get(t, "http://"+appLn.Addr().String()+"/slow")
		slow <- body
	}()
	<-started
	_ = opsLn.Close() // the ops listener fails
	time.Sleep(100 * time.Millisecond)
	close(release)
	if body := <-slow; body != "done" {
		t.Errorf("request in flight got %q, want \"done\"", body)
	}
	select {
	case err := <-served:
		if err == nil {
			t.Error("Serve returned nil after a listener failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
	if !strings.Contains(logs.String(), `"msg":"draining"`) {
		t.Errorf("no drain after the listener failed:\n%s", logs.String())
	}
}
