//go:build integration

package rooms_test

import (
	"bytes"
	"image/png"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bjaksic84/glas/internal/polls"
	"github.com/bjaksic84/glas/internal/rooms"
	"github.com/bjaksic84/glas/internal/store"
)

// createPoll makes a single-choice draft through the route and returns it.
func (e *env) createPoll(t *testing.T, cookie, roomID, question string, options ...string) store.Poll {
	t.Helper()
	form := url.Values{"question": {question}, "kind": {"single"}, "results_visibility": {"live"}, "option": options}
	if resp := e.do(t, post("/host/rooms/"+roomID+"/polls", cookie, form)); resp.code != http.StatusSeeOther {
		t.Fatalf("POST /host/rooms/{id}/polls = %d: %s", resp.code, resp.body)
	}
	list, err := e.db.ListPolls(tctx(t), roomID)
	if err != nil || len(list) == 0 {
		t.Fatalf("ListPolls() = %v, %v", list, err)
	}
	return list[len(list)-1]
}

func (e *env) poll(t *testing.T, id string) store.Poll {
	t.Helper()
	p, err := e.db.PollByID(tctx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// vote writes a participant and their ballot straight in SQL, as S2b's
// ballot endpoint will.
func (e *env) vote(t *testing.T, p store.Poll, optionIDs ...string) {
	t.Helper()
	if _, err := e.db.Pool().Exec(tctx(t), `WITH p AS (INSERT INTO participants (room_id) VALUES ($1) RETURNING id),
		b AS (INSERT INTO ballots (poll_id, participant_id, room_id) SELECT $2, id, $1 FROM p RETURNING participant_id)
		INSERT INTO ballot_choices (poll_id, participant_id, option_id) SELECT $2, participant_id, unnest($3::uuid[]) FROM b`,
		p.RoomID, p.ID, optionIDs); err != nil {
		t.Fatal(err)
	}
}

// fixtureFor returns the fixture whose route prefix pattern starts with,
// and its kind: "room" for /host/rooms/{id}.
func fixtureFor(pattern string, fixtures map[string]string) (id, kind string) {
	for prefix, id := range fixtures {
		if strings.HasPrefix(pattern, prefix) {
			return id, strings.TrimSuffix(strings.TrimPrefix(prefix, "/host/"), "s/{id}")
		}
	}
	return "", ""
}

// Plan S2a, check 2: the editor creates and saves drafts, refuses a bad form
// with its message and keeps what was typed, and edits only drafts.
func TestPollEditor(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")

	bad := url.Values{"question": {"Which law?"}, "kind": {"single"}, "results_visibility": {"live"}, "option": {"Only one", ""}}
	resp := e.do(t, post("/host/rooms/"+room.ID+"/polls", cookie, bad))
	if resp.code != http.StatusUnprocessableEntity || !strings.Contains(resp.body, polls.MsgOptionCount) ||
		!strings.Contains(resp.body, `value="Which law?"`) || !strings.Contains(resp.body, `value="Only one"`) {
		t.Errorf("a poll with one option = %d; want 422 with the message and the form kept", resp.code)
	}
	if list, _ := e.db.ListPolls(tctx(t), room.ID); len(list) != 0 {
		t.Errorf("a refused form saved %d polls", len(list))
	}

	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	if panel := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + room.ID, cookie: cookie}); !strings.Contains(panel.body, "Which law?") ||
		!strings.Contains(panel.body, `<a href="/host/polls/`+p.ID+`">Edit</a>`) || !strings.Contains(panel.body, `<span class="pollno">1</span>`) {
		t.Error("the panel doesn't list the new draft as poll 1 with an Edit link")
	}
	editor := e.do(t, req{method: http.MethodGet, path: "/host/polls/" + p.ID, cookie: cookie})
	if editor.code != http.StatusOK || !strings.Contains(editor.body, `action="/host/polls/`+p.ID+`"`) || !strings.Contains(editor.body, `value="Hooke"`) {
		t.Errorf("the editor = %d; want the form with the draft's options", editor.code)
	}

	multi := url.Values{"question": {"Which laws?"}, "kind": {"multi"}, "max_choices": {"2"}, "results_visibility": {"hidden"},
		"option": {"Newton", "Hooke", "Ohm"}}
	if resp := e.do(t, post("/host/polls/"+p.ID, cookie, multi)); resp.code != http.StatusSeeOther {
		t.Fatalf("saving the draft = %d: %s", resp.code, resp.body)
	}
	if got := e.poll(t, p.ID); got.Kind != "multi" || got.MaxChoices != 2 || got.Visibility != "hidden" || len(got.Options) != 3 || got.Version != 2 {
		t.Errorf("after the save: %+v", got)
	}
	multi.Set("max_choices", "4")
	if resp := e.do(t, post("/host/polls/"+p.ID, cookie, multi)); resp.code != http.StatusUnprocessableEntity ||
		!strings.Contains(resp.body, polls.MsgMaxChoices) || e.poll(t, p.ID).Version != 2 {
		t.Errorf("a bad save = %d; want 422 with the message and no change", resp.code)
	}

	if resp := e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatalf("open = %d", resp.code)
	}
	multi.Set("max_choices", "2")
	if resp := e.do(t, post("/host/polls/"+p.ID, cookie, multi)); resp.code != http.StatusConflict || e.poll(t, p.ID).Version != 3 {
		t.Errorf("saving an open poll = %d; want 409 and no change", resp.code)
	}
	if page := e.do(t, req{method: http.MethodGet, path: "/host/polls/" + p.ID, cookie: cookie}); page.code != http.StatusOK ||
		strings.Contains(page.body, `action="/host/polls/`+p.ID+`"`) || !strings.Contains(page.body, "This poll is open, so it can't change") {
		t.Errorf("an open poll's page = %d; want it read only", page.code)
	}
}

// Plan S2a, checks 3 to 5: open, close, duplicate, move and edit; opening a
// poll while another is open needs the confirmation and closes the other;
// closed is final; closing the room closes its open poll; a closed room
// takes no new poll.
func TestPollActions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	do := func(path string, form url.Values, code int) res {
		t.Helper()
		resp := e.do(t, post(path, cookie, form))
		if resp.code != code {
			t.Errorf("POST %s = %d, want %d: %.300s", path, resp.code, code, resp.body)
		}
		return resp
	}
	state := func(p store.Poll, status string, version int64) {
		t.Helper()
		if got := e.poll(t, p.ID); got.Status != status || got.Version != version {
			t.Errorf("poll %q is %s v%d, want %s v%d", p.Question, got.Status, got.Version, status, version)
		}
	}

	a := e.createPoll(t, cookie, room.ID, "First?", "Yes", "No")
	b := e.createPoll(t, cookie, room.ID, "Second?", "Yes", "No")
	state(a, store.PollDraft, 1)
	do("/host/polls/"+a.ID+"/open", nil, http.StatusSeeOther)
	state(a, store.PollOpen, 2)
	e.vote(t, a, a.Options[0].ID)

	if panel := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + room.ID, cookie: cookie}); !strings.Contains(panel.body,
		"Close poll 1, “First?”, and open this one") {
		t.Error("the confirmation doesn't name the open poll by its number")
	}
	do("/host/polls/"+b.ID+"/open", nil, http.StatusConflict)
	state(b, store.PollDraft, 1)
	do("/host/polls/"+b.ID+"/open", url.Values{"confirm": {"close"}}, http.StatusSeeOther)
	state(a, store.PollClosed, 3)
	state(b, store.PollOpen, 2)
	if res, err := e.db.PollResults(tctx(t), room.ID); err != nil || res[a.ID].Voters != 1 || res[a.ID].Counts[a.Options[0].ID] != 1 {
		t.Errorf("the closed poll's poll_results = %+v (%v), want 1 voter for Yes", res[a.ID], err)
	}
	do("/host/polls/"+a.ID+"/open", nil, http.StatusConflict)
	state(a, store.PollClosed, 3)

	do("/host/polls/"+b.ID+"/close", nil, http.StatusSeeOther)
	state(b, store.PollClosed, 3)
	do("/host/polls/"+b.ID+"/close", nil, http.StatusSeeOther)
	state(b, store.PollClosed, 3)

	dup := do("/host/polls/"+b.ID+"/duplicate", nil, http.StatusSeeOther)
	list, _ := e.db.ListPolls(tctx(t), room.ID)
	if copied := list[len(list)-1]; copied.Question != "Second?" || copied.Status != store.PollDraft ||
		dup.header.Get("Location") != "/host/polls/"+copied.ID {
		t.Errorf("duplicate made %+v and went to %q, want a draft copy and its editor", copied, dup.header.Get("Location"))
	}
	c := e.createPoll(t, cookie, room.ID, "Third?", "Yes", "No")
	do("/host/polls/"+c.ID+"/move", url.Values{"dir": {"up"}}, http.StatusSeeOther)
	if got := e.poll(t, c.ID); got.Position != 3 {
		t.Errorf("after moving up, the third poll is at %d, want 3", got.Position)
	}
	do("/host/polls/"+a.ID+"/move", url.Values{"dir": {"up"}}, http.StatusSeeOther)
	if got := e.poll(t, a.ID); got.Position != 1 {
		t.Errorf("moving the first poll up moved it to %d", got.Position)
	}
	do("/host/polls/"+c.ID, url.Values{"question": {"Third, edited?"}, "kind": {"single"}, "results_visibility": {"hidden"},
		"option": {"Yes", "No"}}, http.StatusSeeOther)
	if got := e.poll(t, c.ID); got.Question != "Third, edited?" || got.Visibility != "hidden" {
		t.Errorf("after the edit: %+v", got)
	}

	d := e.createPoll(t, cookie, room.ID, "Fourth?", "Yes", "No")
	do("/host/polls/"+d.ID+"/open", nil, http.StatusSeeOther)
	do("/host/rooms/"+room.ID+"/close", nil, http.StatusSeeOther)
	state(d, store.PollClosed, 3)
	do("/host/rooms/"+room.ID+"/polls", url.Values{"question": {"Late?"}, "kind": {"single"}, "results_visibility": {"live"},
		"option": {"Yes", "No"}}, http.StatusConflict)
}

// Plan S2a, check 7: the panel shows an open poll's counts from Postgres and
// a closed poll's poll_results, each with per-voter percentages and the
// voters.
func TestPollResultsOnPanel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke", "Ohm")
	e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
	newton, hooke := p.Options[0].ID, p.Options[1].ID
	for _, o := range []string{newton, newton, newton, hooke} {
		e.vote(t, p, o)
	}
	panel := func(what string, wants ...string) {
		t.Helper()
		body := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + room.ID, cookie: cookie}).body
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: the panel lacks %q", what, want)
			}
		}
	}

	panel("open", `<td class="num">3</td><td class="num">75%</td>`, `<td class="num">1</td><td class="num">25%</td>`,
		`<meter min="0" max="100" value="75">`, `<p class="voters">4 voters</p>`)
	e.do(t, post("/host/polls/"+p.ID+"/close", cookie, nil))
	panel("closed", `<td class="num">3</td><td class="num">75%</td>`, `<p class="voters">4 voters</p>`)
}

// Plan S2a, check 11: the QR code is a PNG of the join link, the same for the
// same room and different for another; an archived room has none.
func TestQRCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room, other := e.create(t, cookie, "Physics 101"), e.create(t, cookie, "Physics 102")
	get := func(id string) res {
		return e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + id + "/qr.png", cookie: cookie})
	}
	first := get(room.ID)
	if first.code != http.StatusOK || first.header.Get("Content-Type") != "image/png" {
		t.Fatalf("qr.png = %d %q", first.code, first.header.Get("Content-Type"))
	}
	img, err := png.Decode(strings.NewReader(first.body))
	if err != nil {
		t.Fatalf("qr.png isn't a PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != b.Dy() || b.Dx() < 200 || b.Dx() > 300 {
		t.Errorf("qr.png is %v, want a square of about 256 px", b)
	}
	if again := get(room.ID); !bytes.Equal([]byte(again.body), []byte(first.body)) {
		t.Error("the same room gave two different QR codes")
	}
	if another := get(other.ID); another.code != http.StatusOK || another.body == first.body {
		t.Error("another room's code gave the same QR code")
	}
	e.do(t, post("/host/rooms/"+room.ID+"/archive", cookie, nil))
	if archived := get(room.ID); archived.code != http.StatusNotFound {
		t.Errorf("an archived room's qr.png = %d, want 404", archived.code)
	}
}

// Plan S2a, check 10: poll POSTs count against host_write.
func TestPollWritesShareHostWrite(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	freshMinute(t)
	room := e.create(t, cookie, "Physics 101")                    // 1
	p := e.createPoll(t, cookie, room.ID, "Which law?", "A", "B") // 2
	for i := range 58 {
		if resp := e.do(t, post("/host/polls/"+p.ID+"/move", cookie, url.Values{"dir": {"up"}})); resp.code != http.StatusSeeOther {
			t.Fatalf("POST %d = %d, want 303", i+3, resp.code)
		}
	}
	if resp := e.do(t, post("/host/polls/"+p.ID+"/move", cookie, url.Values{"dir": {"up"}})); resp.code != http.StatusTooManyRequests {
		t.Errorf("the 61st POST in a minute = %d, want 429", resp.code)
	}
	if got := counter(t, e.metrics.RateLimitRejections.WithLabelValues(rooms.HostWriteLimit.Scope)); got != 1 {
		t.Errorf("glas_ratelimit_rejections_total{scope=host_write} = %v, want 1", got)
	}
}
