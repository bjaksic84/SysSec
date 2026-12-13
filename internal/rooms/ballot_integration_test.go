//go:build integration

package rooms_test

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/store"
)

// ballotReq is a ballot for p with the given options.
func ballotReq(room store.Room, p store.Poll, c *http.Cookie, asJSON bool, optionIDs ...string) req {
	return req{method: http.MethodPost, path: "/r/" + room.Code + "/polls/" + p.ID + "/ballot",
		form: url.Values{"option": optionIDs}, participant: c, json: asJSON}
}

// openMulti makes and opens a multi-choice poll of at most two, through the
// routes.
func (e *env) openMulti(t *testing.T, cookie string, room store.Room, options ...string) store.Poll {
	t.Helper()
	form := url.Values{"question": {"Which units?"}, "kind": {"multi"}, "max_choices": {"2"}, "results_visibility": {"live"}, "option": options}
	if resp := e.do(t, post("/host/rooms/"+room.ID+"/polls", cookie, form)); resp.code != http.StatusSeeOther {
		t.Fatalf("create = %d: %.300s", resp.code, resp.body)
	}
	list, _ := e.db.ListPolls(tctx(t), room.ID)
	p := list[len(list)-1]
	if resp := e.do(t, post("/host/polls/"+p.ID+"/open", cookie, url.Values{"confirm": {"close"}})); resp.code != http.StatusSeeOther {
		t.Fatalf("open = %d", resp.code)
	}
	return e.poll(t, p.ID)
}

// liveCounts is an open poll's counts as Postgres has them, by option ID,
// with the voters under "_voters".
func (e *env) liveCounts(t *testing.T, pollID string) map[string]string {
	t.Helper()
	tally, err := e.db.CountBallots(tctx(t), pollID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{"_voters": strconv.FormatInt(tally.Voters, 10)}
	for id, n := range tally.Counts {
		out[id] = strconv.FormatInt(n, 10)
	}
	return out
}

func (e *env) votes(t *testing.T) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, r := range []string{"ok", "duplicate", "rejected"} {
		out[r] = counter(t, e.metrics.Votes.WithLabelValues(r))
	}
	return out
}

// Plan S2b, checks 5 and 6 (decision 9 with 1a and 1b, D-086): every row of
// the ballot's answers, as JSON and as a form, with glas_votes_total.
func TestBallotAnswers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	draft := e.createPoll(t, cookie, room.ID, "Later?", "Yes", "No")
	closed := e.createPoll(t, cookie, room.ID, "Earlier?", "Yes", "No")
	e.do(t, post("/host/polls/"+closed.ID+"/open", cookie, nil))
	p := e.openMulti(t, cookie, room, "Joule", "Watt", "Volt") // closes Earlier?
	joule, watt, volt := p.Options[0].ID, p.Options[1].ID, p.Options[2].ID
	ann, bo := e.join(t, room), e.join(t, room)

	for _, tt := range []struct {
		name    string
		r       req
		code    int
		body    string // in the JSON answer, or in the page
		counted string // glas_votes_total's label, or ""
	}{
		{"counted", ballotReq(room, p, ann, true, joule, watt), 200, `{"status":"ok"}`, "ok"},
		{"a second ballot", ballotReq(room, p, ann, true, volt), 200, `{"status":"already_voted"}`, "duplicate"},
		{"a second ballot, as a form", ballotReq(room, p, ann, false, volt), 303, "", "duplicate"},
		{"a draft", ballotReq(room, draft, bo, true, draft.Options[0].ID), 409, `"poll_not_open"`, "rejected"},
		{"a closed poll", ballotReq(room, closed, bo, true, closed.Options[0].ID), 409, `"poll_not_open"`, "rejected"},
		{"a closed poll, as a form", ballotReq(room, closed, bo, false, closed.Options[0].ID), 409, "That poll has closed.", "rejected"},
		{"no choice", ballotReq(room, p, bo, true), 422, `"invalid_choices"`, "rejected"},
		{"another poll's option", ballotReq(room, p, bo, true, closed.Options[0].ID), 422, `"invalid_choices"`, "rejected"},
		{"too many, as a form", ballotReq(room, p, bo, false, joule, watt, volt), 422, "Choose up to 2 options.", "rejected"},
	} {
		before := e.votes(t)
		resp := e.do(t, tt.r)
		if resp.code != tt.code || !strings.Contains(resp.body, tt.body) {
			t.Errorf("%s = %d %.300s; want %d with %s", tt.name, resp.code, resp.body, tt.code, tt.body)
		}
		if tt.code == 303 && resp.header.Get("Location") != "/r/"+room.Code {
			t.Errorf("%s went to %q, want the page", tt.name, resp.header.Get("Location"))
		}
		after := e.votes(t)
		for label := range after {
			want := before[label]
			if label == tt.counted {
				want++
			}
			if after[label] != want {
				t.Errorf("%s: glas_votes_total{result=%s} = %v, want %v", tt.name, label, after[label], want)
			}
		}
		if tt.name == "too many, as a form" {
			for _, id := range []string{joule, watt, volt} {
				if !strings.Contains(resp.body, `value="`+id+`" checked`) {
					t.Errorf("a refused form didn't keep %s ticked", id)
				}
			}
		}
	}
	if got := e.liveCounts(t, p.ID); got[joule] != "1" || got[watt] != "1" || got[volt] != "0" || got["_voters"] != "1" {
		t.Errorf("counts after one counted ballot = %v", got)
	}
	page := e.do(t, req{method: http.MethodGet, path: "/r/" + room.Code, participant: ann})
	if !strings.Contains(page.body, "You voted for Joule and Watt.") || strings.Contains(page.body, `name="option"`) {
		t.Errorf("after voting, the page has no summary or still a form: %.800s", page.body)
	}
}

// Plan S2b, check 8 (spec section 16): 100 concurrent ballots give exact
// counts in Postgres and in poll_results.
func TestConcurrentBallots(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	p := e.openMulti(t, cookie, room, "A", "B", "C", "D")
	const n = 100
	students := make([]*http.Cookie, n)
	for i := range students {
		students[i] = e.join(t, room)
	}
	want := map[string]int64{}
	choices := make([][]string, n)
	for i := range n {
		choices[i] = []string{p.Options[i%4].ID}
		if i%3 == 0 {
			choices[i] = append(choices[i], p.Options[(i+1)%4].ID)
		}
		for _, id := range choices[i] {
			want[id]++
		}
	}
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Go(func() { codes[i] = e.do(t, ballotReq(room, p, students[i], true, choices[i]...)).code })
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("ballot %d = %d, want 200", i, c)
		}
	}
	exact := store.Tally{Counts: map[string]int64{}, Voters: n}
	for _, o := range p.Options {
		exact.Counts[o.ID] = want[o.ID]
	}
	if got, err := e.db.CountBallots(tctx(t), p.ID); err != nil || !reflect.DeepEqual(got, exact) {
		t.Errorf("Postgres = %+v, %v; want %+v", got, err, exact)
	}
	if resp := e.do(t, post("/host/polls/"+p.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatal(resp.code)
	}
	if got, ok, err := e.db.PollResult(tctx(t), p.ID); err != nil || !ok || !reflect.DeepEqual(got, exact) {
		t.Errorf("poll_results = %+v, %v, %v; want %+v", got, ok, err, exact)
	}
}

// Plan S2b, check 9: ballots racing a close are either counted in
// poll_results or refused with 409; none is lost.
func TestBallotsRacingAClose(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
	p = e.poll(t, p.ID)
	const n = 50
	students := make([]*http.Cookie, n)
	for i := range students {
		students[i] = e.join(t, room)
	}
	// Half the ballots start, the close runs while they're in flight, and
	// the other half come after it.
	var wg sync.WaitGroup
	codes := make([]int, n)
	vote := func(i int) { codes[i] = e.do(t, ballotReq(room, p, students[i], true, p.Options[i%2].ID)).code }
	for i := range n / 2 {
		wg.Go(func() { vote(i) })
	}
	if resp := e.do(t, post("/host/polls/"+p.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatalf("close = %d", resp.code)
	}
	for i := n / 2; i < n; i++ {
		wg.Go(func() { vote(i) })
	}
	wg.Wait()
	var ok int64
	for i, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
		default:
			t.Errorf("ballot %d = %d, want 200 or 409", i, c)
		}
	}
	got, found, err := e.db.PollResult(tctx(t), p.ID)
	if err != nil || !found || got.Voters != ok || got.Counts[p.Options[0].ID]+got.Counts[p.Options[1].ID] != ok {
		t.Errorf("poll_results = %+v (%v, %v) after %d ballots answered 200", got, found, err, ok)
	}
	if ok > n/2 {
		t.Errorf("%d ballots counted, but only %d started before the close", ok, n/2)
	}
	t.Logf("%d of the %d ballots that raced the close were counted; the rest got 409", ok, n/2)
}

// Review finding 1: an upper-case poll ID finds the poll in Postgres, and
// the ballot counts.
func TestBallotWithAnUpperCasePollID(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
	p = e.poll(t, p.ID)
	upper := p
	upper.ID = strings.ToUpper(p.ID)
	if resp := e.do(t, ballotReq(room, upper, e.join(t, room), true, p.Options[0].ID)); resp.code != http.StatusOK {
		t.Fatalf("ballot = %d", resp.code)
	}
	if got := e.liveCounts(t, p.ID)["_voters"]; got != "1" {
		t.Errorf("voters after a ballot by an upper-case ID = %q, want 1", got)
	}
}

// Review finding 2: a client that leaves while its ballot's transaction runs
// doesn't cancel it, so the ballot commits and a retry finds it counted.
// The test holds the participant's row, so the ballot waits
// inside its transaction while the client goes.
func TestBallotOutlivesTheClient(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
	p = e.poll(t, p.ID)
	student := e.join(t, room)
	hold, err := e.db.Pool().Begin(tctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.WithoutCancel(tctx(t))) }()
	if _, err := hold.Exec(tctx(t), "SELECT 1 FROM participants WHERE id = $1 FOR UPDATE", mustVerify(t, e, room, student)); err != nil {
		t.Fatal(err)
	}
	ctx, leave := context.WithCancel(tctx(t))
	r := ballotReq(room, p, student, true, p.Options[0].ID)
	r.ctx = ctx
	answered := make(chan res, 1)
	go func() { answered <- e.do(t, r) }()
	e.waitForLock(t)
	leave()
	if err := hold.Rollback(tctx(t)); err != nil {
		t.Fatal(err)
	}
	<-answered
	if got, _ := e.db.CountBallots(tctx(t), p.ID); got.Voters != 1 {
		t.Fatalf("the ballot of a client that left: %d voters in Postgres, want 1", got.Voters)
	}
}

// waitForLock waits until a statement of this test's database waits for a
// lock.
func (e *env) waitForLock(t *testing.T) {
	t.Helper()
	for range 250 {
		var n int
		if err := e.db.Pool().QueryRow(tctx(t), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("nothing waited for a lock within 5 s")
}

// Review finding 3: a ballot sent as multipart/form-data, as fetch sends a
// FormData, counts like a URL-encoded one.
func TestMultipartBallot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	p := e.openMulti(t, cookie, room, "Joule", "Watt", "Volt")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("option", p.Options[0].ID)
	_ = mw.WriteField("option", p.Options[2].ID)
	_ = mw.Close()
	hr := httptest.NewRequestWithContext(tctx(t), http.MethodPost, "/r/"+room.Code+"/polls/"+p.ID+"/ballot", &body)
	hr.Header.Set("Content-Type", mw.FormDataContentType())
	hr.Header.Set("Accept", "application/json")
	hr.AddCookie(e.join(t, room))
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, hr)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Errorf("a multipart ballot = %d %s, want 200 ok", rec.Code, rec.Body.String())
	}
	if got := e.liveCounts(t, p.ID); got[p.Options[0].ID] != "1" || got[p.Options[2].ID] != "1" {
		t.Errorf("counts after a multipart ballot = %v", got)
	}
}

// Review finding 9: a JSON client gets spec section 6's error shape for a
// 503 too, here with Valkey gone.
func TestParticipantFailuresAnswerJSON(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
	student := e.join(t, room)
	_ = e.kv.Close()
	resp := e.do(t, ballotReq(room, e.poll(t, p.ID), student, true, p.Options[0].ID))
	if resp.code != http.StatusServiceUnavailable || !strings.Contains(resp.body, `{"error":{"code":"unavailable"`) {
		t.Errorf("a ballot with Valkey gone = %d %s, want 503 unavailable as JSON", resp.code, resp.body)
	}
}
