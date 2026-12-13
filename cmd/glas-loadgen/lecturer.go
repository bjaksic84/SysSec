package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// lecturer drives the room through the /host routes, as a signed-in user,
// with the same forms a browser posts.
type lecturer struct {
	base   *url.URL
	client *http.Client
	roomID string
	code   string
}

func newLecturer(base *url.URL, transport http.RoundTripper) *lecturer {
	jar, _ := cookiejar.New(nil) // never fails without options
	return &lecturer{base: base, client: &http.Client{
		Transport: transport, Jar: jar, Timeout: 30 * time.Second,
		// The answers are 303s whose target the lecturer reads itself.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// errRetry marks an answer worth trying again: a network error, 502 or 503,
// as a restarting replica gives (spec section 4).
var errRetry = errors.New("retryable")

// answer is a response, read whole: its status, headers and body.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// do sends a request and reads its answer; a network error, 502 or 503 is
// errRetry.
func do(ctx context.Context, c *http.Client, method, target string, form url.Values, accept string) (answer, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := c.Do(req)
	if err != nil {
		return answer{}, fmt.Errorf("%s %s: %w: %w", method, req.URL.Path, errRetry, err)
	}
	defer func() { _ = resp.Body.Close() }()
	a := answer{status: resp.StatusCode, header: resp.Header}
	if a.body, err = io.ReadAll(resp.Body); err != nil {
		return a, fmt.Errorf("%s %s: %w: %w", method, req.URL.Path, errRetry, err)
	}
	if a.status == http.StatusBadGateway || a.status == http.StatusServiceUnavailable {
		return a, fmt.Errorf("%s %s: %w: %d", method, req.URL.Path, errRetry, a.status)
	}
	return a, nil
}

// lecturerRetries are the waits between the lecturer's attempts at a read or
// a write that is safe to repeat, while serve restarts (D-141).
var lecturerRetries = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

// retry runs f until it succeeds, fails with an error that isn't errRetry,
// or has had every retry.
func retry[T any](ctx context.Context, f func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		v, err := f()
		if err == nil || !errors.Is(err, errRetry) || attempt == len(lecturerRetries) {
			return v, err
		}
		select {
		case <-ctx.Done():
			return v, ctx.Err()
		case <-time.After(lecturerRetries[attempt]):
		}
	}
}

// post sends a form and wants a 303; it returns the redirect's target.
func (l *lecturer) post(ctx context.Context, path string, form url.Values) (string, error) {
	if form == nil {
		form = url.Values{}
	}
	a, err := do(ctx, l.client, http.MethodPost, l.base.JoinPath(path).String(), form, "")
	if err != nil {
		return "", err
	}
	if a.status != http.StatusSeeOther {
		return "", fmt.Errorf("POST %s: %d", path, a.status)
	}
	return a.header.Get("Location"), nil
}

// postRetry is post for a write that is safe to repeat: opening or closing
// a poll, closing or archiving the room.
func (l *lecturer) postRetry(ctx context.Context, path string, form url.Values) (string, error) {
	return retry(ctx, func() (string, error) { return l.post(ctx, path, form) })
}

// get reads a page, retried; anything but 200 is an error.
func (l *lecturer) get(ctx context.Context, path, accept string) ([]byte, error) {
	return retry(ctx, func() ([]byte, error) {
		a, err := do(ctx, l.client, http.MethodGet, l.base.JoinPath(path).String(), nil, accept)
		if err == nil && a.status != http.StatusOK {
			err = fmt.Errorf("GET %s: %d", path, a.status)
		}
		return a.body, err
	})
}

// signIn signs in. A wrong password lands back on the login page.
func (l *lecturer) signIn(ctx context.Context, email, password string) error {
	to, err := l.post(ctx, "/login", url.Values{"email": {email}, "password": {password}})
	if err != nil {
		return err
	}
	if to != "/host" {
		return errors.New("sign-in refused: check the email and the password (for make loadgen, delete .dev/run/loadgen_password to create the lecturer again)")
	}
	return nil
}

var joinCode = regexp.MustCompile(`<p class="joincode">([A-Z0-9]{6})</p>`)

// createRoom creates the room: its ID from the redirect, its join code from
// the panel.
func (l *lecturer) createRoom(ctx context.Context) error {
	to, err := l.post(ctx, "/host/rooms", url.Values{"title": {"glas-loadgen " + time.Now().UTC().Format(time.RFC3339)}})
	if err != nil {
		return err
	}
	id, ok := strings.CutPrefix(to, "/host/rooms/")
	if !ok || id == "" {
		return fmt.Errorf("creating the room went to %q", to)
	}
	l.roomID = id
	panel, err := l.get(ctx, "/host/rooms/"+id, "")
	if err != nil {
		return err
	}
	m := joinCode.FindSubmatch(panel)
	if m == nil {
		return errors.New("the panel shows no join code")
	}
	l.code = string(m[1])
	return nil
}

var openForm = regexp.MustCompile(`action="/host/polls/([0-9a-f-]{36})/open"`)

// draftIDs are the polls the panel offers to open: its drafts.
func draftIDs(panel []byte) map[string]bool {
	ids := map[string]bool{}
	for _, m := range openForm.FindAllSubmatch(panel, -1) {
		ids[string(m[1])] = true
	}
	return ids
}

// openPoll creates a three-option, single-choice, live poll and opens it.
// The new poll's ID is the draft the panel gained. Creating isn't safe to
// repeat, so after a failed create the lecturer looks for the poll it made
// before creating again.
func (l *lecturer) openPoll(ctx context.Context, n int) (string, error) {
	form := url.Values{"question": {"Question " + strconv.Itoa(n)}, "kind": {"single"}, "max_choices": {"1"},
		"results_visibility": {"live"}, "option": {"A", "B", "C"}}
	panel, err := l.get(ctx, "/host/rooms/"+l.roomID, "")
	if err != nil {
		return "", err
	}
	before := draftIDs(panel)
	for attempt := 0; ; attempt++ {
		_, perr := l.post(ctx, "/host/rooms/"+l.roomID+"/polls", form)
		if perr != nil && (!errors.Is(perr, errRetry) || attempt == len(lecturerRetries)) {
			return "", perr
		}
		panel, err := l.get(ctx, "/host/rooms/"+l.roomID, "")
		if err != nil {
			return "", err
		}
		var added []string
		for id := range draftIDs(panel) {
			if !before[id] {
				added = append(added, id)
			}
		}
		switch {
		case len(added) == 1:
			_, err := l.postRetry(ctx, "/host/polls/"+added[0]+"/open", url.Values{"confirm": {"close"}})
			return added[0], err
		case len(added) > 1:
			return "", errors.New("a retried create added two polls")
		case perr == nil:
			return "", errors.New("the new poll isn't on the panel")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(lecturerRetries[attempt]):
		}
	}
}

// closePoll closes the poll and returns its final counts, read from the
// room's state, whose poll is the last closed one while none is open.
func (l *lecturer) closePoll(ctx context.Context, id string) (map[string]int64, error) {
	if _, err := l.postRetry(ctx, "/host/polls/"+id+"/close", nil); err != nil {
		return nil, err
	}
	b, err := l.get(ctx, "/r/"+l.code+"/state", "application/json")
	if err != nil {
		return nil, err
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	if s.Poll == nil || s.Poll.ID != id || s.Poll.Results == nil || !s.Poll.Results.Final {
		return nil, fmt.Errorf("state after closing poll %s has no final results for it", id)
	}
	return s.Poll.Results.Counts, nil
}

func (l *lecturer) closeRoom(ctx context.Context) error {
	_, err := l.postRetry(ctx, "/host/rooms/"+l.roomID+"/close", nil)
	return err
}

// state is the part of GET /r/{code}/state the load generator reads.
type state struct {
	Room struct {
		Status string `json:"status"`
	} `json:"room"`
	Poll *struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Options []struct {
			ID string `json:"id"`
		} `json:"options"`
		Results *struct {
			Counts map[string]int64 `json:"counts"`
			Final  bool             `json:"final"`
		} `json:"results"`
	} `json:"poll"`
	MyBallot []string `json:"my_ballot"`
}
