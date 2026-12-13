// Command glas-loadgen drives a Glas room the way a lecture does, and fails
// when Glas loses a vote or a count (spec section 4, "The proof"; D-151).
// A lecturer opens a poll every -poll-every and closes it a period later;
// -clients participants read the room's state every second and vote once in
// each open poll, retrying as a browser user would; each closed poll's final
// counts must equal the ballots that counted.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

type options struct {
	base      *url.URL
	email     string
	password  string
	clients   int
	duration  time.Duration
	pollEvery time.Duration
	jsonPath  string
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	o, err := parseOptions(args, stdin, stderr, getenv)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(stderr, "glas-loadgen: %v\n", err)
		}
		return 2
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, err := loadgen(ctx, o, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "glas-loadgen: %v\n", err)
		return 1
	}
	report(stdout, st)
	if o.jsonPath != "" {
		b, _ := json.MarshalIndent(st, "", "  ")
		if err := os.WriteFile(o.jsonPath, append(b, '\n'), 0o600); err != nil { //nolint:gosec // G703: -json names the report file on purpose.
			fmt.Fprintf(stderr, "glas-loadgen: %v\n", err)
			return 1
		}
	}
	if len(st.Failures) > 0 {
		return 1
	}
	return 0
}

// parseOptions reads the flags, and the password from
// GLAS_LOADGEN_PASSWORD_FILE or the first line of stdin, never a flag.
func parseOptions(args []string, stdin io.Reader, stderr io.Writer, getenv func(string) string) (options, error) {
	fs := flag.NewFlagSet("glas-loadgen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("url", "http://localhost:8080", "Glas's public URL")
	var o options
	fs.StringVar(&o.email, "email", "", "the lecturer's email (required); the password comes from GLAS_LOADGEN_PASSWORD_FILE or stdin")
	fs.IntVar(&o.clients, "clients", 300, "participants")
	fs.DurationVar(&o.duration, "duration", 2*time.Minute, "how long polls keep opening")
	fs.DurationVar(&o.pollEvery, "poll-every", 10*time.Second, "how often the lecturer opens a new poll")
	fs.StringVar(&o.jsonPath, "json", "", "write the report as JSON to this file")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	u, err := url.Parse(*base)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		return o, fmt.Errorf("-url %q: want http:// or https:// and a host", *base)
	case o.email == "":
		return o, errors.New("-email is required")
	case o.clients < 1 || o.duration <= 0:
		return o, errors.New("-clients and -duration must be positive")
	case o.pollEvery < 10*time.Second:
		// A ballot's limit is 10 a minute per participant, retries included,
		// and the lecturer's 60 a minute (S6a review, finding 5).
		return o, errors.New("-poll-every must be at least 10s, for the ballot and host_write limits")
	}
	o.base = u
	var raw string
	if f := getenv("GLAS_LOADGEN_PASSWORD_FILE"); f != "" {
		b, err := os.ReadFile(f) //nolint:gosec // G304: the variable names the file on purpose.
		if err != nil {
			return o, fmt.Errorf("GLAS_LOADGEN_PASSWORD_FILE: %w", err)
		}
		raw = string(b)
	} else if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(stderr, "Password: ") // not echoed (S6a review, finding 6)
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(stderr)
		if err != nil {
			return o, fmt.Errorf("read the password: %w", err)
		}
		raw = string(b)
	} else {
		raw, _ = bufio.NewReader(stdin).ReadString('\n')
	}
	o.password = strings.TrimRight(raw, "\r\n")
	if o.password == "" {
		return o, errors.New("no password: set GLAS_LOADGEN_PASSWORD_FILE or pass it on stdin")
	}
	return o, nil
}

// counting is a RoundTripper that counts answers by status code.
type counting struct {
	next http.RoundTripper
	st   *stats
}

func (c counting) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(r)
	if err == nil {
		c.st.add(func(s *stats) { s.Statuses[resp.StatusCode]++; s.version(resp.Header.Get("X-Glas-Version")) })
	}
	return resp, err
}

// loadgen runs the lecture and judges it.
func loadgen(ctx context.Context, o options, log io.Writer) (*stats, error) {
	st := newStats()
	st.Clients = o.clients
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.MaxIdleConnsPerHost = o.clients
	transport := counting{next: base, st: st}
	start := time.Now()

	l := newLecturer(o.base, transport)
	if err := l.signIn(ctx, o.email, o.password); err != nil {
		return nil, err
	}
	if err := l.createRoom(ctx); err != nil {
		return nil, err
	}
	fmt.Fprintf(log, "glas-loadgen: room %s, %d clients, polls every %v for %v\n", l.code, o.clients, o.pollEvery, o.duration)

	// Participants run until the room closes, with a margin after the lecture.
	pctx, cancel := context.WithTimeout(ctx, o.duration+time.Minute)
	defer cancel()
	var wg sync.WaitGroup
	ps := make([]*participant, o.clients)
	for i := range ps {
		p := newParticipant(o.base, l.code, transport, st)
		ps[i] = p
		wg.Go(func() { p.run(pctx) })
		time.Sleep(5 * time.Millisecond) // about 200 joins a second, under participant_new
	}

	// Each period: a new poll opens, stays open for the period, and closes;
	// then its final counts are read.
	final := map[string]map[string]int64{}
	end := time.Now().Add(o.duration)
	for n := 1; ctx.Err() == nil && (n == 1 || time.Now().Before(end)); n++ {
		id, err := l.openPoll(ctx, n)
		if err != nil {
			return nil, err
		}
		st.add(func(s *stats) { s.Polls++ })
		select {
		case <-ctx.Done():
		case <-time.After(o.pollEvery):
		}
		counts, err := l.closePoll(context.WithoutCancel(ctx), id)
		if err != nil {
			return nil, err
		}
		final[id] = counts
	}
	if err := l.closeRoom(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	waitFor(&wg, 30*time.Second)
	cancel()
	wg.Wait()
	// Archived, the run's room leaves the lecturer's list of rooms (D-146).
	// A failure is noted, not a failed run.
	if _, err := l.postRetry(context.WithoutCancel(ctx), "/host/rooms/"+l.roomID+"/archive", nil); err != nil {
		st.add(func(s *stats) { s.note("archiving the room: " + err.Error()) })
	}
	for _, p := range ps { // every run has returned: wg.Wait above
		for id := range final {
			if p.joined && !p.voted[id] {
				st.MissedPolls++
			}
		}
	}
	st.Duration = time.Since(start)
	st.judge(final)
	return st, nil
}

// waitFor waits for wg, at most d.
func waitFor(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// think is a participant's pause before voting: 0 to 3 s.
func think() time.Duration { return rand.N(3 * time.Second) } //nolint:gosec // G404: a simulated pause.

// report prints the summary table and the verdict.
func report(w io.Writer, s *stats) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(k string, v any) { fmt.Fprintf(tw, "%s\t%v\n", k, v) }
	row("clients", s.Clients)
	row("polls", s.Polls)
	row("votes ok", s.VotesOK)
	row("votes late", s.VotesLate)
	row("votes failed", s.VotesFailed)
	row("vote retries", s.VoteRetries)
	row("join failures", s.JoinFailures)
	row("missed polls", s.MissedPolls)
	codes := make([]string, 0, len(s.Statuses))
	for _, c := range slices.Sorted(maps.Keys(s.Statuses)) {
		codes = append(codes, fmt.Sprintf("%d: %d", c, s.Statuses[c]))
	}
	row("HTTP statuses", strings.Join(codes, ", "))
	versions := make([]string, 0, len(s.Versions))
	for _, v := range slices.Sorted(maps.Keys(s.Versions)) {
		versions = append(versions, fmt.Sprintf("%s: %d", v, s.Versions[v]))
	}
	row("responses by version", strings.Join(versions, ", "))
	row("duration", s.Duration.Round(time.Second))
	_ = tw.Flush()
	for _, n := range s.Notes {
		fmt.Fprintf(w, "note: %s\n", n)
	}
	if len(s.Failures) == 0 {
		fmt.Fprintln(w, "PASS")
		return
	}
	for _, f := range s.Failures {
		fmt.Fprintf(w, "FAIL: %s\n", f)
	}
}
