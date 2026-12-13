package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestServeWithMissingConfigListsEveryProblem(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := run([]string{"serve"}, &stdout, &stderr, noEnv)
	if code != exitFail {
		t.Errorf("exit code %d, want %d", code, exitFail)
	}
	for _, name := range []string{"GLAS_PUBLIC_URL", "GLAS_DATABASE_URL", "GLAS_REDIS_URL", "GLAS_SECRET_KEYS"} {
		if !strings.Contains(stderr.String(), name) {
			t.Errorf("stderr does not name %s:\n%s", name, stderr.String())
		}
	}
}

// TestServeHelperProcess is not a test: TestServeDrainsOnSIGTERM runs the test
// binary again with only this function selected, so the child process is the
// real glas serve.
func TestServeHelperProcess(t *testing.T) {
	if os.Getenv("GLAS_TEST_SERVE_HELPER") != "1" {
		t.Skip("helper process for TestServeDrainsOnSIGTERM")
	}
	os.Exit(run([]string{"serve"}, os.Stdout, os.Stderr, os.LookupEnv))
}

// freePorts asks the OS for two loopback ports, holding both until both are
// known so they differ. Another process could still take one before the child
// binds it; the child then fails with a clear listen error in its output.
func freePorts(t *testing.T) (string, string) {
	t.Helper()
	var lc net.ListenConfig
	a, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	return a.Addr().String(), b.Addr().String()
}

// lockedBuffer collects the child's output while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func status(t *testing.T, url string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// body returns a GET response's body, or "" when the request fails.
func body(t *testing.T, url string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

type child struct {
	cmd      *exec.Cmd
	out      *lockedBuffer
	exited   chan error
	app, ops string   // base URLs
	secrets  []string // passwords in the child's URLs
}

// output is the child's stdout and stderr with every password from its URLs
// redacted, so a test that fails because of a leak doesn't print the secret.
func (c *child) output() string {
	s := c.out.String()
	for _, p := range c.secrets {
		s = strings.ReplaceAll(s, p, "[redacted]")
	}
	return s
}

// startServe runs the real glas serve in a child process and waits until it
// answers. With env, which sets real Postgres and Valkey URLs (integration
// tests), that means /readyz is 200. Without, the URLs point at a closed
// port, /readyz stays 503, and /livez answering is the signal.
func startServe(t *testing.T, drainDelay time.Duration, env ...string) *child {
	t.Helper()
	c := spawnServe(t, drainDelay, env...)
	if len(env) > 0 {
		c.waitFor(t, "/readyz")
	} else {
		c.waitFor(t, "/livez")
	}
	return c
}

// spawnServe starts glas serve in a child process without waiting for it.
// env entries come last, so they override the defaults (os/exec keeps the
// last value of a duplicate key).
func spawnServe(t *testing.T, drainDelay time.Duration, env ...string) *child {
	t.Helper()
	appAddr, opsAddr := freePorts(t)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServeHelperProcess$")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GLAS_") { // the developer's own settings stay out
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env,
		"GLAS_TEST_SERVE_HELPER=1",
		"GLAS_PUBLIC_URL=http://localhost:8080",
		// Port 1 is closed: no real server answers, whatever runs on this machine.
		"GLAS_DATABASE_URL=postgres://glas@127.0.0.1:1/glas",
		"GLAS_REDIS_URL=redis://127.0.0.1:1/0",
		"GLAS_SECRET_KEYS="+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		"GLAS_ADDR="+appAddr,
		"GLAS_OPS_ADDR="+opsAddr,
		"GLAS_DRAIN_DELAY="+drainDelay.String(),
		"GLAS_SHUTDOWN_TIMEOUT=3s",
		"GLAS_HOSTNAME=glas-sigterm-test",
	)
	cmd.Env = append(cmd.Env, env...)
	c := &child{cmd: cmd, out: &lockedBuffer{}, exited: make(chan error, 1), app: "http://" + appAddr, ops: "http://" + opsAddr}
	for _, kv := range env {
		_, v, _ := strings.Cut(kv, "=")
		if u, err := url.Parse(v); err == nil {
			if p, ok := u.User.Password(); ok && p != "" {
				c.secrets = append(c.secrets, p)
			}
		}
	}
	cmd.Stdout, cmd.Stderr = c.out, c.out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { c.exited <- cmd.Wait() }()
	return c
}

// waitFor polls an ops path until it answers 200.
func (c *child) waitFor(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for status(t, c.ops+path) != http.StatusOK {
		select {
		case err := <-c.exited:
			t.Fatalf("glas serve exited early (%v):\n%s", err, c.output())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("glas serve: %s never answered 200:\n%s", path, c.output())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (c *child) sigterm(t *testing.T) {
	t.Helper()
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

// waitDraining polls /readyz until it reports draining. The status alone
// proves nothing: /readyz is 503 before SIGTERM too, when Postgres and Valkey
// don't answer.
func (c *child) waitDraining(t *testing.T, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !strings.Contains(body(t, c.ops+"/readyz"), `"draining"`) {
		if time.Now().After(deadline) {
			t.Fatalf("/readyz did not turn 503 within %v of SIGTERM", within)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Acceptance (spec S0): a real SIGTERM to glas serve turns /readyz to 503
// while /livez and the app keep answering, then the process drains and exits 0.
func TestServeDrainsOnSIGTERM(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM")
	}
	t.Parallel()
	const drainDelay = 2 * time.Second
	c := startServe(t, drainDelay)

	sent := time.Now()
	c.sigterm(t)
	c.waitDraining(t, drainDelay/2)
	if got := status(t, c.ops+"/livez"); got != http.StatusOK {
		t.Errorf("/livez during the drain = %d, want 200", got)
	}
	if got := status(t, c.app+"/version"); got != http.StatusOK {
		t.Errorf("app during the drain delay = %d, want 200", got)
	}

	select {
	case err := <-c.exited:
		if err != nil {
			t.Fatalf("glas serve exited with %v, want 0:\n%s", err, c.out.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("glas serve did not exit after SIGTERM:\n%s", c.out.String())
	}
	if elapsed := time.Since(sent); elapsed < drainDelay {
		t.Errorf("exited %v after SIGTERM, before the %v drain delay ended", elapsed, drainDelay)
	}

	// Every stdout line is JSON with host and version; the drain is logged.
	msgs := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(c.out.String()))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "{") {
			continue // the test framework's own PASS lines
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Errorf("log line is not JSON: %q", line)
			continue
		}
		if rec["host"] != "glas-sigterm-test" || rec["version"] == nil {
			t.Errorf("log line without host or version: %q", line)
		}
		if msg, ok := rec["msg"].(string); ok {
			msgs[msg] = true
		}
	}
	for _, m := range []string{"starting", "serving", "draining", "drained"} {
		if !msgs[m] {
			t.Errorf("no %q log line in:\n%s", m, c.out.String())
		}
	}
}

// A second SIGTERM during the drain ends the process at once, for an operator
// who doesn't want to wait.
func TestServeSecondSignalStopsAtOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM")
	}
	t.Parallel()
	c := startServe(t, 30*time.Second)
	c.sigterm(t)
	c.waitDraining(t, 5*time.Second)
	sent := time.Now()
	c.sigterm(t)
	select {
	case err := <-c.exited:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("exit = %v, want death by signal", err)
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
			t.Errorf("exit = %v, want killed by SIGTERM", err)
		}
		if elapsed := time.Since(sent); elapsed > 5*time.Second {
			t.Errorf("took %v to stop after the second signal", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a second SIGTERM did not stop glas serve")
	}
}

func fetch(t *testing.T, method, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// The real binary serves the start page, its CSS and the 404 page, and keeps
// 405 for a wrong method on a real route.
func TestServeServesPages(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the helper process needs SIGTERM")
	}
	t.Parallel()
	c := startServe(t, 0)
	tests := []struct {
		method, path string
		wantStatus   int
		wantBody     string
	}{
		{http.MethodGet, "/", http.StatusOK, "served by glas-sigterm-test"},
		{http.MethodGet, "/static/glas.css", http.StatusOK, "--accent: #"},
		{http.MethodGet, "/no/such/page", http.StatusNotFound, "There’s no page at this address"},
		{http.MethodGet, "/livez", http.StatusNotFound, "There’s no page at this address"},
		{http.MethodPost, "/version", http.StatusMethodNotAllowed, ""},
	}
	for _, tt := range tests {
		status, body := fetch(t, tt.method, c.app+tt.path)
		if status != tt.wantStatus || !strings.Contains(body, tt.wantBody) {
			t.Errorf("%s %s = %d, want %d with %q; body %.120q", tt.method, tt.path, status, tt.wantStatus, tt.wantBody, body)
		}
	}
	c.sigterm(t)
	if err := <-c.exited; err != nil {
		t.Errorf("glas serve exited with %v:\n%s", err, c.out.String())
	}
}
