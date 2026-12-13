package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// D-151: a ballot is retried after a 503 and counts once with
// already_voted; a 409 poll_not_open is late, not failed, and isn't retried.
func TestBallotRetries(t *testing.T) {
	t.Parallel()
	saved := voteRetries
	t.Cleanup(func() { voteRetries = saved })
	voteRetries = []time.Duration{time.Millisecond, time.Millisecond}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/json" || r.FormValue("option") != "o1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"status":"already_voted"}`))
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	p := newParticipant(base, "ABCDEF", http.DefaultTransport, newStats())
	if err := p.ballot(context.Background(), "p1", "o1"); err != nil || calls.Load() != 2 {
		t.Errorf("ballot = %v after %d calls; want nil after 2", err, calls.Load())
	}

	for body, late := range map[string]bool{`{"error":{"code":"poll_not_open"}}`: true, `{"error":{"code":"not_joined"}}`: false} {
		refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(body))
		}))
		calls.Store(0)
		base, _ = url.Parse(refused.URL)
		p = newParticipant(base, "ABCDEF", http.DefaultTransport, newStats())
		err := p.ballot(context.Background(), "p1", "o1")
		refused.Close()
		if err == nil || errors.Is(err, errLate) != late || calls.Load() != 1 {
			t.Errorf("%s = %v after %d calls; want late %v after 1", body, err, calls.Load(), late)
		}
	}
}

// Spec section 4: the run fails on a failed vote or join, and on final
// counts that differ from the ballots that counted, option by option.
func TestJudge(t *testing.T) {
	t.Parallel()
	final := map[string]map[string]int64{"p1": {"a": 2, "b": 1, "c": 0}}
	good := func() *stats {
		s := newStats()
		s.add(func(s *stats) { s.counted("p1", "a"); s.counted("p1", "a"); s.counted("p1", "b") })
		return s
	}
	s := good()
	s.judge(final)
	if len(s.Failures) != 0 {
		t.Fatalf("a good run failed: %v", s.Failures)
	}
	for name, change := range map[string]func(*stats){
		"a failed vote":                func(s *stats) { s.VotesFailed = 1 },
		"a failed join":                func(s *stats) { s.JoinFailures = 1 },
		"a vote counted twice":         func(s *stats) { s.ballots["p1"]["b"] = 0 },
		"a lost vote":                  func(s *stats) { s.counted("p1", "b") },
		"a vote for an unknown option": func(s *stats) { s.counted("p1", "z") },
		"a poll without final counts":  func(s *stats) { s.counted("p2", "a") },
	} {
		s := good()
		change(s)
		s.judge(final)
		if len(s.Failures) == 0 {
			t.Errorf("%s: the run passed", name)
		}
	}
}

// D-151: the lecturer finds polls by the panel's open forms, which every
// draft has without JavaScript, and the join code by its class.
func TestPanelHooks(t *testing.T) {
	t.Parallel()
	const id = "3c4d5e6f-4b3a-4c5d-8e6f-0a1b2c3d4e5f"
	panel := []byte(`<p class="joincode">K7MXQ2</p>
<form method="post" action="/host/polls/` + id + `/open"><button type="submit">Open</button></form>
<form method="post" action="/host/polls/` + id + `/duplicate"><button class="link" type="submit">Duplicate</button></form>`)
	if ids := draftIDs(panel); len(ids) != 1 || !ids[id] {
		t.Errorf("draftIDs = %v, want %s", ids, id)
	}
	if m := joinCode.FindSubmatch(panel); m == nil || string(m[1]) != "K7MXQ2" {
		t.Errorf("join code = %q", m)
	}
}

// Plan S6a, design 1: the password comes from a file or stdin, never a
// flag, and -email is required.
func TestParseOptions(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	o, err := parseOptions([]string{"-email", "ana@example.org"}, strings.NewReader("from stdin\n"), &bytes.Buffer{}, env(nil))
	if err != nil || o.password != "from stdin" || o.clients != 300 {
		t.Errorf("stdin: %+v, %v", o, err)
	}
	f := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(f, []byte("from a file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o, err = parseOptions([]string{"-email", "ana@example.org"}, strings.NewReader("ignored\n"), &bytes.Buffer{},
		env(map[string]string{"GLAS_LOADGEN_PASSWORD_FILE": f}))
	if err != nil || o.password != "from a file" {
		t.Errorf("file: %+v, %v", o, err)
	}
	for _, args := range [][]string{{}, {"-email", "a@b", "-password", "x"}, {"-email", "a@b", "-url", "ftp://x"},
		{"-email", "a@b", "-poll-every", "5s"}} {
		if _, err := parseOptions(args, strings.NewReader("pw\n"), &bytes.Buffer{}, env(nil)); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

// Plan S6b, check 2 (design 5): responses count by X-Glas-Version, per
// second since the start.
func TestCountingVersions(t *testing.T) {
	t.Parallel()
	version := "v1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Glas-Version", version)
	}))
	defer srv.Close()
	st := newStats()
	c := &http.Client{Transport: counting{next: http.DefaultTransport, st: st}}
	for i := range 3 {
		if i == 2 {
			version = "v2"
		}
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if st.Versions["v1"] != 2 || st.Versions["v2"] != 1 || len(st.PerSecond["v1"]) == 0 || st.PerSecond["v1"][0] != 2 {
		t.Errorf("versions %v, per second %v; want v1 2 and v2 1, v1's 2 in second 0", st.Versions, st.PerSecond)
	}
}

// Plan S6b, check 2 (design 2): the lecturer retries a post answered 503,
// and gives up on a refusal.
func TestLecturerRetries(t *testing.T) {
	t.Parallel()
	saved := lecturerRetries
	t.Cleanup(func() { lecturerRetries = saved })
	lecturerRetries = []time.Duration{time.Millisecond, time.Millisecond}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 || r.URL.Path == "/refused" {
			w.WriteHeader(map[bool]int{true: http.StatusConflict, false: http.StatusServiceUnavailable}[r.URL.Path == "/refused"])
			return
		}
		w.Header().Set("Location", "/done")
		w.WriteHeader(http.StatusSeeOther)
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	l := newLecturer(base, http.DefaultTransport)
	if to, err := l.postRetry(context.Background(), "/open", nil); err != nil || to != "/done" || calls.Load() != 2 {
		t.Errorf("postRetry = %q, %v after %d calls; want /done after 2", to, err, calls.Load())
	}
	calls.Store(5)
	if _, err := l.postRetry(context.Background(), "/refused", nil); err == nil || calls.Load() != 6 {
		t.Errorf("a 409 = %v after %d calls; want an error after 1", err, calls.Load()-5)
	}
}
