//go:build integration

package rooms_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bjaksic84/glas/internal/store"
)

// Plan S3d, checks 2.1, 2.3 and 2.4 (D-105, D-151): the presenter view shows
// the join code and QR, reloads every 3 s while the room is open, and shows
// results only as D-079 allows a participant; the panel has a Refresh link;
// no page loads a script but session.js.
func TestPresenterViewAndPanel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	live := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	later := e.createPoll(t, cookie, room.ID, "Which unit?", "Joule", "Watt")
	hidden := e.createPoll(t, cookie, room.ID, "Ready?", "Yes", "No")
	for _, p := range []struct {
		poll store.Poll
		vis  string
	}{{later, "after_close"}, {hidden, "hidden"}} {
		form := url.Values{"question": {p.poll.Question}, "kind": {"single"}, "results_visibility": {p.vis},
			"option": {p.poll.Options[0].Label, p.poll.Options[1].Label}}
		if resp := e.do(t, post("/host/polls/"+p.poll.ID, cookie, form)); resp.code != http.StatusSeeOther {
			t.Fatalf("save %s = %d: %.300s", p.vis, resp.code, resp.body)
		}
	}
	later, hidden = e.poll(t, later.ID), e.poll(t, hidden.ID) // saving a draft replaces its options (D-076)
	open := func(p store.Poll) {
		t.Helper()
		if resp := e.do(t, post("/host/polls/"+p.ID+"/open", cookie, url.Values{"confirm": {"close"}})); resp.code != http.StatusSeeOther {
			t.Fatalf("open = %d", resp.code)
		}
	}
	present := func() string {
		t.Helper()
		resp := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + room.ID + "/present", cookie: cookie})
		if resp.code != http.StatusOK {
			t.Fatalf("GET present = %d", resp.code)
		}
		return resp.body
	}
	refresh := `<meta http-equiv="refresh" content="3; url=/host/rooms/` + room.ID + `/present">`

	// A live poll with a vote: the presenter view shows its results.
	open(live)
	e.castBallot(t, live, live.Options[0].ID)
	body := present()
	for _, want := range []string{
		`<p class="joincode">` + room.Code + `</p>`,
		`<img class="qr" src="/host/rooms/` + room.ID + `/qr.png"`,
		"/r/" + room.Code,
		refresh, "Which law?", "1 voter",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("presenter view, live poll: lacks %s", want)
		}
	}
	if strings.Contains(body, "participant.js") || strings.Contains(body, `class="vote"`) {
		t.Error("the presenter view loads a live script or draws a vote form")
	}

	// The panel: a Refresh link and the presenter view's, no live script.
	panel := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + room.ID, cookie: cookie}).body
	for _, want := range []string{
		`<a href="/host/rooms/` + room.ID + `#polls">Refresh</a>`,
		`href="/host/rooms/` + room.ID + `/present"`,
	} {
		if !strings.Contains(panel, want) {
			t.Errorf("the panel lacks %s", want)
		}
	}
	if strings.Contains(panel, "room.js") || strings.Contains(panel, "http-equiv") {
		t.Error("the panel loads room.js or reloads itself")
	}

	// after_close: no counts while open, the final ones once closed.
	open(later)
	e.castBallot(t, later, later.Options[1].ID)
	if body := present(); !strings.Contains(body, "Which unit?") || strings.Contains(body, "voter") ||
		!strings.Contains(body, "Results appear when the poll closes.") {
		t.Errorf("presenter view, open after_close poll: want the question, no counts and the note:\n%.1500s", body)
	}
	if resp := e.do(t, post("/host/polls/"+later.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatalf("close = %d", resp.code)
	}
	if body := present(); !strings.Contains(body, "1 voter") {
		t.Errorf("presenter view, closed after_close poll: want the final counts:\n%.1500s", body)
	}

	// hidden: never on the presenter view, open or closed; the panel shows
	// them.
	open(hidden)
	e.castBallot(t, hidden, hidden.Options[0].ID)
	if body := present(); !strings.Contains(body, "Ready?") || strings.Contains(body, "voter") {
		t.Errorf("presenter view, open hidden poll: want the question and no counts:\n%.1500s", body)
	}
	if resp := e.do(t, post("/host/polls/"+hidden.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatalf("close = %d", resp.code)
	}
	if body := present(); strings.Contains(body, "voter") || !strings.Contains(body, "The lecturer keeps these results private.") {
		t.Errorf("presenter view, closed hidden poll: want no counts:\n%.1500s", body)
	}
	panel = e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + room.ID, cookie: cookie}).body
	if _, rest, ok := strings.Cut(panel, `id="poll-`+hidden.ID+`"`); !ok || !strings.Contains(strings.Split(rest, "<section")[0], "1 voter") {
		t.Errorf("the panel doesn't show the hidden poll's counts")
	}

	// A closed room: the ended text, and no reload.
	if resp := e.do(t, post("/host/rooms/"+room.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatalf("close room = %d", resp.code)
	}
	if body := present(); strings.Contains(body, refresh) || !strings.Contains(body, "This lecture has ended") {
		t.Errorf("a closed room's presenter view: want the ended text and no reload:\n%.1500s", body)
	}
}
