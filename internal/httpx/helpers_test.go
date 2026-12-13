package httpx

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/version"
)

// syncBuffer collects log output written from server goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var testInfo = version.Info{Version: "1.2.3", Commit: "abc123", Accent: "#2563eb"}

// newServer builds a Server with test options; mutate adjusts them first.
func newServer(t *testing.T, mutate func(*Options)) (*Server, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	public, err := url.Parse("https://glas.example.org")
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		Addr:            "127.0.0.1:0",
		OpsAddr:         "127.0.0.1:0",
		PublicURL:       public,
		Hostname:        "glas-test-1",
		Version:         testInfo,
		DrainDelay:      0,
		ShutdownTimeout: 5 * time.Second,
		Logger:          slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Metrics:         metrics.New(testInfo),
	}
	if mutate != nil {
		mutate(&opts)
	}
	s, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, logs
}

type running struct {
	app, ops string // base URLs
	stop     context.CancelFunc
	finished chan struct{} // closed when Serve returns
	err      error         // what Serve returned; read only after finished
}

// start serves s on loopback ports chosen by the OS. stop plays the part of
// SIGTERM; finished closes when Serve returns, and err holds its result.
func start(t *testing.T, s *Server) *running {
	t.Helper()
	var lc net.ListenConfig
	appLn, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	opsLn, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &running{
		app:      "http://" + appLn.Addr().String(),
		ops:      "http://" + opsLn.Addr().String(),
		stop:     stop,
		finished: make(chan struct{}),
	}
	go func() {
		r.err = s.Serve(ctx, appLn, opsLn)
		close(r.finished)
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-r.finished:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop")
		}
	})
	return r
}

var testClient = &http.Client{Timeout: 5 * time.Second}

// get returns the status code and body of a GET, or 0 when the request fails.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := testClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// waitFor polls cond every 10 ms until it holds or the timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
