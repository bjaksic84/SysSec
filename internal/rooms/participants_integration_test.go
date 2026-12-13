//go:build integration

package rooms_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/bjaksic84/glas/internal/httpx"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/rooms"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/version"
	"github.com/bjaksic84/glas/internal/web"
)

const peerKey = "203.0.113.7" // env.do's RemoteAddr, as httpx.IPKey has it

func cookieNamed(resp res, name string) *http.Cookie {
	for _, c := range (&http.Response{Header: resp.header}).Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// join opens the room's page as a new student and returns their cookie.
func (e *env) join(t *testing.T, room store.Room) *http.Cookie {
	t.Helper()
	resp := e.do(t, req{method: http.MethodGet, path: "/r/" + room.Code})
	c := cookieNamed(resp, rooms.ParticipantCookieName(room.ID))
	if resp.code != http.StatusOK || c == nil {
		t.Fatalf("GET /r/{code} = %d, cookie %v", resp.code, c != nil)
	}
	return &http.Cookie{Name: c.Name, Value: c.Value}
}

func (e *env) participantsIn(t *testing.T, roomID string) int64 {
	t.Helper()
	n, err := e.db.CountParticipants(tctx(t), roomID)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// freeCode is a valid code no room holds.
func (e *env) freeCode(t *testing.T) string {
	t.Helper()
	for {
		c := rooms.NewCode()
		if _, err := e.db.RoomByCode(tctx(t), c); err != nil {
			return c
		}
	}
}

// Plan S2b, check 1 (decision 9, D-085): a typed code is normalised; a
// malformed one is 422 and an unknown or archived one 404, on the start page
// with the typed code kept; a page's code is redirected to its canonical
// spelling, since cookie paths are case-sensitive.
func TestJoin(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	archived := e.create(t, cookie, "Last term")
	e.do(t, post("/host/rooms/"+archived.ID+"/archive", cookie, nil))
	typed := " " + strings.ToLower(room.Code[:3]) + "-" + strings.ToLower(room.Code[3:]) + " "

	resp := e.do(t, post("/join", "", url.Values{"code": {typed}}))
	if resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/r/"+room.Code {
		t.Errorf("POST /join %q = %d to %q, want 303 to /r/%s", typed, resp.code, resp.header.Get("Location"), room.Code)
	}
	for _, tt := range []struct {
		code, msg string
		status    int
	}{
		{"abc", "A room code has 6 letters and digits", http.StatusUnprocessableEntity},
		{"ABCDE0", "A room code has 6 letters and digits", http.StatusUnprocessableEntity},
		{e.freeCode(t), "No room has that code", http.StatusNotFound},
		{archived.Code, "No room has that code", http.StatusNotFound},
	} {
		resp := e.do(t, post("/join", "", url.Values{"code": {tt.code}}))
		if resp.code != tt.status || !strings.Contains(resp.body, tt.msg) || !strings.Contains(resp.body, `value="`+tt.code+`"`) {
			t.Errorf("POST /join %q = %d; want %d with %q and the code kept: %.300s", tt.code, resp.code, tt.status, tt.msg, resp.body)
		}
	}
	resp = e.do(t, req{method: http.MethodGet, path: "/r/" + strings.ToLower(room.Code)})
	if resp.code != http.StatusMovedPermanently || resp.header.Get("Location") != "/r/"+room.Code {
		t.Errorf("GET /r/{lower case} = %d to %q, want 301 to /r/%s", resp.code, resp.header.Get("Location"), room.Code)
	}
}

// Plan S2b, check 2 (decision 8, D-084): an open room's page issues one
// participant and its cookie, signed for the room, HttpOnly, SameSite=Lax,
// for /r/{code}, 30 days, Secure; it keeps a valid cookie; a cookie whose
// participant is gone gets a new participant.
func TestParticipantPage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")

	resp := e.do(t, req{method: http.MethodGet, path: "/r/" + room.Code})
	c := cookieNamed(resp, rooms.ParticipantCookieName(room.ID))
	switch {
	case resp.code != http.StatusOK || c == nil:
		t.Fatalf("GET /r/{code} = %d, cookie %v", resp.code, c)
	case !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/r/"+room.Code || c.MaxAge != 30*24*3600:
		t.Errorf("cookie attributes: HttpOnly %v, Secure %v, SameSite %v, Path %q, MaxAge %d", c.HttpOnly, c.Secure, c.SameSite, c.Path, c.MaxAge)
	case resp.header.Get("Cache-Control") != "no-store":
		t.Errorf("Cache-Control = %q, want no-store", resp.header.Get("Cache-Control"))
	case !strings.Contains(resp.body, "Physics 101") || !strings.Contains(resp.body, "No poll is open"):
		t.Errorf("the page lacks the title or the no-poll note: %.500s", resp.body)
	}
	id, ok := e.cookies.Verify(room.ID, c.Value)
	if !ok {
		t.Fatal("the issued cookie doesn't verify for its room")
	}
	held := &http.Cookie{Name: c.Name, Value: c.Value}
	again := e.do(t, req{method: http.MethodGet, path: "/r/" + room.Code, participant: held})
	if again.code != http.StatusOK || cookieNamed(again, c.Name) != nil || e.participantsIn(t, room.ID) != 1 {
		t.Errorf("a second visit = %d, new cookie %v, %d participants; want 200, none, 1",
			again.code, cookieNamed(again, c.Name) != nil, e.participantsIn(t, room.ID))
	}
	if _, err := e.db.Pool().Exec(tctx(t), "DELETE FROM participants WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	purged := e.do(t, req{method: http.MethodGet, path: "/r/" + room.Code, participant: held})
	if n := cookieNamed(purged, c.Name); n == nil || n.Value == c.Value || e.participantsIn(t, room.ID) != 1 {
		t.Errorf("a cookie whose participant is gone: new cookie %v, %d participants; want a new one", n != nil, e.participantsIn(t, room.ID))
	}

	// Review finding 7: a HEAD, which ServeMux matches to GET patterns,
	// creates no participant.
	before := e.participantsIn(t, room.ID)
	if head := e.do(t, req{method: http.MethodHead, path: "/r/" + room.Code}); cookieNamed(head, c.Name) != nil || e.participantsIn(t, room.ID) != before {
		t.Errorf("HEAD /r/{code}: cookie %v, %d participants; want none and %d", cookieNamed(head, c.Name) != nil, e.participantsIn(t, room.ID), before)
	}

	// make run's loopback http:// URL: the same cookie without Secure (D-058).
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	pages, _ := web.New(web.Options{Version: "1", Hostname: "test", Accent: "#2563eb", Logger: logger})
	plain, err := rooms.NewParticipants(rooms.ParticipantOptions{DB: e.db, Pages: pages, Limiter: kv.NewLimiter(e.kv, []byte("k")),
		Metrics: metrics.New(version.Info{}), Logger: logger,
		Snapshots: rooms.NewSnapshots(e.db), Cookies: e.cookies, PlainCookies: true})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, rt := range plain.Routes() {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(tctx(t), http.MethodGet, "/r/"+room.Code, nil))
	if pc := cookieNamed(res{header: rec.Header()}, c.Name); pc == nil || pc.Secure || !pc.HttpOnly {
		t.Errorf("with PlainCookies: cookie %+v; want one without Secure, still HttpOnly", pc)
	}
}

// Plan S2b, check 4 (decision 9): a closed room's page reads "This lecture
// has ended" and shows its last poll's results, without a cookie or a new
// participant; its ballot POST is 409.
func TestClosedRoom(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	held := e.join(t, room)
	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
	e.castBallot(t, p, e.poll(t, p.ID).Options[1].ID)
	if resp := e.do(t, post("/host/rooms/"+room.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatal(resp.code)
	}

	resp := e.do(t, req{method: http.MethodGet, path: "/r/" + room.Code})
	if resp.code != http.StatusOK || !strings.Contains(resp.body, "This lecture has ended") || !strings.Contains(resp.body, "Which law?") ||
		!strings.Contains(resp.body, "1 voter") {
		t.Errorf("a closed room's page = %d: %.600s", resp.code, resp.body)
	}
	if c := cookieNamed(resp, rooms.ParticipantCookieName(room.ID)); c != nil || e.participantsIn(t, room.ID) != 2 {
		t.Errorf("a closed room issued a cookie (%v) or a participant (%d, want 2)", c != nil, e.participantsIn(t, room.ID))
	}
	ballot := req{method: http.MethodPost, path: "/r/" + room.Code + "/polls/" + p.ID + "/ballot", participant: held, json: true,
		form: url.Values{"option": {e.poll(t, p.ID).Options[0].ID}}}
	if resp := e.do(t, ballot); resp.code != http.StatusConflict || !strings.Contains(resp.body, `"poll_not_open"`) {
		t.Errorf("a ballot in a closed room = %d %s, want 409 poll_not_open", resp.code, resp.body)
	}
}

func mustVerify(t *testing.T, e *env, room store.Room, c *http.Cookie) string {
	t.Helper()
	id, ok := e.cookies.Verify(room.ID, c.Value)
	if !ok {
		t.Fatal("the cookie doesn't verify")
	}
	return id
}

// fill takes a limit to its maximum for a value, as if that many requests
// had come, so the next is the first one over.
func (e *env) fill(t *testing.T, lim kv.Limit, value string) {
	t.Helper()
	l := kv.NewLimiter(e.kv, []byte(strings.Repeat("s", 32)))
	for range lim.Max {
		if _, _, err := l.Hit(tctx(t), lim, value); err != nil {
			t.Fatal(err)
		}
	}
}

// Plan S2b, check 12 (decision 10, D-087): each participant limit refuses the
// first request over it with 429 and Retry-After, counted by scope, and no
// Valkey key holds the client's address.
func TestParticipantLimits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	held := e.join(t, room)
	who := mustVerify(t, e, room, held)
	freshMinute(t)
	refused := func(name string, r req, lim kv.Limit) {
		t.Helper()
		before := counter(t, e.metrics.RateLimitRejections.WithLabelValues(lim.Scope))
		resp := e.do(t, r)
		if resp.code != http.StatusTooManyRequests || resp.header.Get("Retry-After") == "" {
			t.Errorf("%s over %s = %d, Retry-After %q; want 429 with one", name, lim.Scope, resp.code, resp.header.Get("Retry-After"))
		}
		if got := counter(t, e.metrics.RateLimitRejections.WithLabelValues(lim.Scope)); got != before+1 {
			t.Errorf("%s: glas_ratelimit_rejections_total{scope=%s} = %v, want %v", name, lim.Scope, got, before+1)
		}
	}

	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
	e.fill(t, rooms.BallotLimit, who)
	refused("a ballot", req{method: http.MethodPost, path: "/r/" + room.Code + "/polls/" + p.ID + "/ballot",
		form: url.Values{"option": {e.poll(t, p.ID).Options[0].ID}}, participant: held, json: true}, rooms.BallotLimit)

	// Review finding 8: the 429 page is static; it doesn't build the
	// room's snapshot for every refused request.
	over := e.do(t, req{method: http.MethodPost, path: "/r/" + room.Code + "/polls/" + p.ID + "/ballot",
		form: url.Values{"option": {e.poll(t, p.ID).Options[0].ID}}, participant: held})
	if over.code != http.StatusTooManyRequests || !strings.Contains(over.body, "Too many requests") || strings.Contains(over.body, "Which law?") {
		t.Errorf("a form over the ballot limit = %d; want 429 with the message and without the poll: %.400s", over.code, over.body)
	}

	e.fill(t, rooms.ParticipantNewLimit, httpx.IPKey(netip.MustParseAddr(peerKey)))
	before := e.participantsIn(t, room.ID)
	refused("a new participant", req{method: http.MethodGet, path: "/r/" + room.Code}, rooms.ParticipantNewLimit)
	if e.participantsIn(t, room.ID) != before {
		t.Error("a refused new participant was created")
	}
	if resp := e.do(t, req{method: http.MethodGet, path: "/r/" + room.Code, participant: held}); resp.code != http.StatusOK {
		t.Errorf("a joined student's page while participant_new is full = %d, want 200", resp.code)
	}

	e.fill(t, rooms.JoinLimit, httpx.IPKey(netip.MustParseAddr(peerKey)))
	refused("POST /join", post("/join", "", url.Values{"code": {room.Code}}), rooms.JoinLimit)
	refused("an unknown code", req{method: http.MethodGet, path: "/r/" + e.freeCode(t)}, rooms.JoinLimit)
	refused("a ballot without a cookie", req{method: http.MethodPost, path: "/r/" + room.Code + "/polls/" + p.ID + "/ballot",
		form: url.Values{"option": {e.poll(t, p.ID).Options[0].ID}}}, rooms.JoinLimit)

	keys, err := e.kv.Redis().Keys(tctx(t), e.kv.Key("*")).Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if strings.Contains(k, peerKey) {
			t.Errorf("a Valkey key holds the client's address: %s", k)
		}
	}
}

// Plan S2b, check 11 (2c): every participant route with a {code} is 404 for
// a malformed, unknown and archived code, and every one with a {pollID} for
// another room's poll and an unknown or malformed ID, in HTML and JSON.
func TestParticipantRoutesAre404(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	other := e.create(t, cookie, "Physics 102")
	archived := e.create(t, cookie, "Last term")
	e.do(t, post("/host/rooms/"+archived.ID+"/archive", cookie, nil))
	elsewhere := e.createPoll(t, cookie, other.ID, "Elsewhere?", "A", "B")
	e.do(t, post("/host/polls/"+elsewhere.ID+"/open", cookie, nil))
	held := e.join(t, room)
	form := url.Values{"option": {elsewhere.Options[0].ID}}

	for _, rt := range e.participants.Routes() {
		method, pattern, _ := strings.Cut(rt.Pattern, " ")
		if !strings.Contains(pattern, "{code}") {
			continue
		}
		bad := map[string][2]string{ // name: code, poll ID
			"a malformed code":  {"ZZZ", elsewhere.ID},
			"an unknown code":   {e.freeCode(t), elsewhere.ID},
			"an archived code":  {archived.Code, elsewhere.ID},
			"another room poll": {room.Code, elsewhere.ID},
			"an unknown poll":   {room.Code, "00000000-0000-4000-8000-000000000000"},
			"a malformed poll":  {room.Code, "not-a-poll"},
		}
		if pattern != "/r/{code}" { // the page redirects another spelling; everything else is 404 (D-091)
			bad["another spelling"] = [2]string{strings.ToLower(room.Code), elsewhere.ID}
		}
		for name, v := range bad {
			if strings.HasSuffix(name, "poll") && !strings.Contains(pattern, "{pollID}") {
				continue
			}
			path := strings.NewReplacer("{code}", v[0], "{pollID}", v[1]).Replace(pattern)
			if strings.Contains(path, "{") {
				t.Fatalf("%s: no fixture for this wildcard; add one", rt.Pattern)
			}
			for _, asJSON := range []bool{false, true} {
				r := req{method: method, path: path, participant: held, json: asJSON}
				if method == http.MethodPost {
					r.form = form
				}
				resp := e.do(t, r)
				ok := resp.code == http.StatusNotFound && strings.Contains(resp.body, "no page at this address")
				if asJSON {
					ok = resp.code == http.StatusNotFound && strings.Contains(resp.body, `"not_found"`)
				}
				if !ok {
					t.Errorf("%s, %s, JSON %v = %d, want 404: %.200s", rt.Pattern, name, asJSON, resp.code, resp.body)
				}
			}
		}
	}
}

// Plan S2b, checks 3 and 11 (2c): every participant POST answers 403
// not_joined, or 303 to the page for a form, without a valid cookie of its
// room, and writes nothing.
func TestParticipantWritesNeedTheirCookie(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	other := e.create(t, cookie, "Physics 102")
	p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
	e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
	p = e.poll(t, p.ID)
	held := e.join(t, room)
	id := mustVerify(t, e, room, held)
	otherID := mustVerify(t, e, room, e.join(t, room))
	_, sig, _ := strings.Cut(held.Value, ".")
	name := rooms.ParticipantCookieName(room.ID)
	theirs := e.join(t, other)

	forged := map[string]*http.Cookie{
		"no cookie":                 nil,
		"a changed signature":       {Name: name, Value: id + "." + strings.Repeat("A", len(sig))},
		"another participant's ID":  {Name: name, Value: otherID + "." + sig},
		"another room's cookie":     {Name: name, Value: theirs.Value},
		"another room's, as issued": theirs,
		"a key not in the list":     {Name: name, Value: rooms.NewParticipantCookies([][]byte{[]byte(strings.Repeat("x", 32))}).Sign(room.ID, id)},
	}
	form := url.Values{"option": {p.Options[0].ID}}
	for _, rt := range e.participants.Routes() {
		method, pattern, _ := strings.Cut(rt.Pattern, " ")
		if method != http.MethodPost || !strings.HasPrefix(pattern, "/r/{code}") {
			continue
		}
		path := strings.NewReplacer("{code}", room.Code, "{pollID}", p.ID).Replace(pattern)
		for what, c := range forged {
			if resp := e.do(t, req{method: method, path: path, form: form, participant: c, json: true}); resp.code != http.StatusForbidden ||
				!strings.Contains(resp.body, `"not_joined"`) {
				t.Errorf("%s with %s (JSON) = %d %s, want 403 not_joined", rt.Pattern, what, resp.code, resp.body)
			}
			if resp := e.do(t, req{method: method, path: path, form: form, participant: c}); resp.code != http.StatusSeeOther ||
				resp.header.Get("Location") != "/r/"+room.Code {
				t.Errorf("%s with %s (form) = %d to %q, want 303 to the page", rt.Pattern, what, resp.code, resp.header.Get("Location"))
			}
		}
	}
	var ballots int
	if err := e.db.Pool().QueryRow(tctx(t), `SELECT count(*) FROM ballots`).Scan(&ballots); err != nil || ballots != 0 {
		t.Errorf("forged cookies wrote %d ballots (%v)", ballots, err)
	}
}

// Plan S2b, check 11 (2c, decision 4): every participant POST has an entry
// here naming its limit, and is refused with 429 once that limit is full. A
// POST without an entry fails, so a new one needs its check.
func TestEveryParticipantWriteIsChecked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	freshMinute(t)
	type write struct {
		lim kv.Limit
		req func() (req, string) // the request, and the key its limit counts
	}
	ipKey := httpx.IPKey(netip.MustParseAddr(peerKey))
	writes := map[string]write{
		"POST /join": {lim: rooms.JoinLimit, req: func() (req, string) {
			return post("/join", "", url.Values{"code": {e.create(t, cookie, "Room").Code}}), ipKey
		}},
		"POST /r/{code}/polls/{pollID}/ballot": {lim: rooms.BallotLimit, req: func() (req, string) {
			room := e.create(t, cookie, "Room")
			p := e.createPoll(t, cookie, room.ID, "Which law?", "Newton", "Hooke")
			e.do(t, post("/host/polls/"+p.ID+"/open", cookie, nil))
			student := e.join(t, room)
			return req{method: http.MethodPost, path: "/r/" + room.Code + "/polls/" + p.ID + "/ballot",
				form: url.Values{"option": {e.poll(t, p.ID).Options[0].ID}}, participant: student}, mustVerify(t, e, room, student)
		}},
	}
	for _, rt := range e.participants.Routes() {
		if !strings.HasPrefix(rt.Pattern, "POST ") {
			continue
		}
		w, ok := writes[rt.Pattern]
		if !ok {
			t.Errorf("%s has no check here; say which limit it counts against", rt.Pattern)
			continue
		}
		r, key := w.req()
		e.fill(t, w.lim, key)
		if resp := e.do(t, r); resp.code != http.StatusTooManyRequests {
			t.Errorf("%s with %s full = %d, want 429", rt.Pattern, w.lim.Scope, resp.code)
		}
	}
}

// Plan S2b, check 16 (spec section 7, plan 1f): the panel shows how many
// joined beside each poll's voters, so stuffing is visible.
func TestPanelShowsParticipants(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	room := e.create(t, cookie, "Physics 101")
	for range 3 {
		e.join(t, room)
	}
	panel := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + room.ID, cookie: cookie})
	if !strings.Contains(panel.body, "3 joined") {
		t.Errorf("the panel doesn't show 3 joined: %.800s", panel.body)
	}
}
