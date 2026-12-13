//go:build integration

package rooms_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/rooms"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/testenv"
	"github.com/bjaksic84/glas/internal/version"
	"github.com/bjaksic84/glas/internal/web"
	"github.com/bjaksic84/glas/migrations"
)

const pw = "correct horse battery staple"

type env struct {
	db           *store.DB
	hasher       *auth.Hasher
	metrics      *metrics.Metrics
	mux          *http.ServeMux
	host         *rooms.Host
	kv           *kv.Client
	participants *rooms.Participants
	cookies      *rooms.ParticipantCookies
}

func tctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func newEnv(t *testing.T) *env {
	t.Helper()
	u := testenv.DatabaseURL(t)
	m, err := store.NewMigrator(config.Secret(u), migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Up(tctx(t)); err != nil {
		t.Fatal(err)
	}
	_ = m.Close()
	db, err := store.Open(tctx(t), config.Secret(u), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	prefix := testenv.RedisPrefix(t)
	c, err := kv.Open(config.Secret(testenv.RedisURL(t)), prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	e := &env{db: db, metrics: metrics.New(version.Info{}), mux: http.NewServeMux(), kv: c}
	if e.hasher, err = auth.NewHasher(auth.Params{Memory: 64, Time: 2, Threads: 1}); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	pages, err := web.New(web.Options{Version: "1.2.3", Hostname: "test", Accent: "#2563eb", Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	limiter := kv.NewLimiter(c, []byte(strings.Repeat("s", 32)))
	a, err := auth.New(auth.Options{
		DB: db, Sessions: auth.NewSessions(c, time.Hour), Limiter: limiter, Hasher: e.hasher,
		Pages:   pages,
		Metrics: e.metrics, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	public, _ := url.Parse("https://glas.example.org")
	snapshots := rooms.NewSnapshots(db)
	e.host, err = rooms.New(rooms.Options{
		DB: db, Auth: a, Pages: pages, Limiter: limiter, Metrics: e.metrics, Logger: logger,
		PublicURL: public, Snapshots: snapshots,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.cookies = rooms.NewParticipantCookies([][]byte{[]byte(strings.Repeat("p", 32))})
	e.participants, err = rooms.NewParticipants(rooms.ParticipantOptions{
		DB: db, Pages: pages, Limiter: limiter, Metrics: e.metrics, Logger: logger,
		Snapshots: snapshots, Cookies: e.cookies,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.mux.Handle("POST /login", a.Login())
	for _, rt := range append(e.host.Routes(), e.participants.Routes()...) {
		e.mux.Handle(rt.Pattern, rt.Handler)
	}
	e.mux.Handle("GET /", pages.NotFound())
	return e
}

func (e *env) user(t *testing.T, email, name, role string) store.User {
	t.Helper()
	h := e.hasher.Hash(pw)
	u, err := e.db.CreateUser(tctx(t), store.NewUser{Email: email, PasswordHash: h, Role: role, DisplayName: name},
		store.AuditEvent{Action: "user.create"})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

type req struct {
	method, path string
	form         url.Values
	cookie       string
	json         bool
	ctx          context.Context // the request's; tctx(t) when nil
	participant  *http.Cookie    // a participant cookie, glas_p_{roomID}
}

type res struct {
	code   int
	header http.Header
	body   string
}

func (e *env) do(t *testing.T, r req) res {
	t.Helper()
	var body io.Reader
	if r.form != nil {
		body = strings.NewReader(r.form.Encode())
	}
	ctx := r.ctx
	if ctx == nil {
		ctx = tctx(t)
	}
	hr := httptest.NewRequestWithContext(ctx, r.method, r.path, body)
	hr.RemoteAddr = "203.0.113.7:51234"
	if r.form != nil {
		hr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if r.cookie != "" {
		hr.AddCookie(&http.Cookie{Name: auth.CookieName, Value: r.cookie})
	}
	if r.participant != nil {
		hr.AddCookie(r.participant)
	}
	if r.json {
		hr.Header.Set("Accept", "application/json")
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, hr)
	b, _ := io.ReadAll(rec.Result().Body)
	return res{rec.Code, rec.Header(), string(b)}
}

func (e *env) signIn(t *testing.T, email string) string {
	t.Helper()
	resp := e.do(t, req{method: http.MethodPost, path: "/login", form: url.Values{"email": {email}, "password": {pw}}})
	for _, c := range (&http.Response{Header: resp.header}).Cookies() {
		if c.Name == auth.CookieName && c.Value != "" {
			return c.Value
		}
	}
	t.Fatalf("%s couldn't sign in: %d", email, resp.code)
	return ""
}

func post(path, cookie string, form url.Values) req {
	if form == nil {
		form = url.Values{}
	}
	return req{method: http.MethodPost, path: path, form: form, cookie: cookie}
}

// create makes a room through the route and returns it.
func (e *env) create(t *testing.T, cookie, title string) store.Room {
	t.Helper()
	resp := e.do(t, post("/host/rooms", cookie, url.Values{"title": {title}}))
	id, ok := strings.CutPrefix(resp.header.Get("Location"), "/host/rooms/")
	if resp.code != http.StatusSeeOther || !ok {
		t.Fatalf("POST /host/rooms = %d to %q: %s", resp.code, resp.header.Get("Location"), resp.body)
	}
	r, err := e.db.RoomByID(tctx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (e *env) room(t *testing.T, id string) store.Room {
	t.Helper()
	r, err := e.db.RoomByID(tctx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func counter(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

var codePattern = regexp.MustCompile(`^[A-HJKMNP-Z2-9]{6}$`)

// Plan S1d, check 2: a lecturer creates a room, lands on its panel, and sees
// its code, its join link and the defaults (D-070). A bad title gets 422.
func TestCreateRoom(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ana := e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")

	r := e.create(t, cookie, "  Physics 101  ")
	if r.OwnerID != ana.ID || r.Title != "Physics 101" || !codePattern.MatchString(r.Code) || r.Status != store.RoomOpen {
		t.Errorf("created room = %+v; want an open room with a code", r)
	}
	panel := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + r.ID, cookie: cookie})
	for _, want := range []string{
		"<h1>Physics 101</h1>", `<p class="joincode">` + r.Code + `</p>`, "https://glas.example.org/r/" + r.Code,
	} {
		if panel.code != http.StatusOK || !strings.Contains(panel.body, want) {
			t.Errorf("the panel (%d) lacks %q", panel.code, want)
		}
	}
	if list := e.do(t, req{method: http.MethodGet, path: "/host", cookie: cookie}); !strings.Contains(list.body, `href="/host/rooms/`+r.ID+`"`) {
		t.Error("the list doesn't link the new room")
	}

	for name, title := range map[string]string{
		"empty": "   ", "121 characters": strings.Repeat("t", 121),
		// Review, finding 7: Postgres refuses NUL (a 503 before), and
		// control and bidi characters would reach the projector.
		"a NUL": "Physics\x00", "a bell": "Physics\a 101", "a bidi override": "Physics \u202e101",
	} {
		if resp := e.do(t, post("/host/rooms", cookie, url.Values{"title": {title}})); resp.code != http.StatusUnprocessableEntity ||
			!strings.Contains(resp.body, `class="error"`) {
			t.Errorf("%s title = %d, want 422 with the error", name, resp.code)
		}
	}
}

// Plan S1d, check 3 (spec section 7): another lecturer's room is 404 on every
// route with an {id}, the same page as an unknown path, and nothing changes.
// An unknown or malformed ID is 404 too; an admin reaches the room; signed
// out, every route redirects to /login.
func TestAnotherLecturersRoomIs404(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	e.user(t, "bo@example.org", "Bo", store.RoleLecturer)
	admin := e.user(t, "root@example.org", "Root", store.RoleAdmin)
	ana, bo, root := e.signIn(t, "ana@example.org"), e.signIn(t, "bo@example.org"), e.signIn(t, "root@example.org")
	// Review, finding 6: each kind of bad ID has a lecturer of its own, so no
	// one spends more than a third of host_write as routes are added.
	e.user(t, "cy@example.org", "Cy", store.RoleLecturer)
	e.user(t, "dee@example.org", "Dee", store.RoleLecturer)
	sender := map[string]string{"an unknown room": ana, "a malformed ID": e.signIn(t, "cy@example.org"),
		"bytes that aren't UTF-8": e.signIn(t, "dee@example.org")}
	room := e.create(t, ana, "Ana's room")
	poll := e.createPoll(t, ana, room.ID, "Which law?", "Newton", "Hooke")
	unknown := e.do(t, req{method: http.MethodGet, path: "/host/no-such-page", cookie: bo})
	form := url.Values{"title": {"Taken over"}, "question": {"Taken over"},
		"kind": {"single"}, "results_visibility": {"live"}, "option": {"A", "B"}, "dir": {"up"}, "confirm": {"close"}}

	routes := e.host.Routes()
	withID := 0
	for _, rt := range routes {
		method, pattern, _ := strings.Cut(rt.Pattern, " ")
		r := req{method: method, path: pattern}
		if method == http.MethodPost {
			r.form = form
		}
		if resp := e.do(t, r); resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/login" {
			t.Errorf("%s signed out = %d to %q, want 303 to /login", rt.Pattern, resp.code, resp.header.Get("Location"))
		}
		if !strings.Contains(pattern, "{id}") {
			continue
		}
		// Review, finding 1: an {id} gets an entity of its own kind, owned by
		// Ana. A poll route sent a room ID would be 404 without any check.
		fixture := map[string]string{"/host/rooms/{id}": room.ID, "/host/polls/{id}": poll.ID}
		target, kind := fixtureFor(pattern, fixture)
		if target == "" {
			t.Fatalf("%s: no fixture for this kind of {id}; add one owned by Ana", rt.Pattern)
		}
		withID++
		for who, id := range map[string]string{
			"another lecturer's " + kind: "",
			"an unknown room":            "00000000-0000-4000-8000-000000000000",
			"a malformed ID":             "not-a-uuid",
			"bytes that aren't UTF-8":    "%FF",
		} {
			cookie := sender[who]
			if id == "" {
				id, cookie = target, bo
			}
			r.path, r.cookie, r.json = strings.ReplaceAll(pattern, "{id}", id), cookie, false
			if resp := e.do(t, r); resp.code != http.StatusNotFound || resp.body != unknown.body {
				t.Errorf("%s, %s = %d; want 404 with the unknown path's page", rt.Pattern, who, resp.code)
			}
			r.json = true
			if resp := e.do(t, r); resp.code != http.StatusNotFound || !strings.Contains(resp.body, `"code":"not_found"`) {
				t.Errorf("%s, %s, JSON = %d %s; want 404 not_found", rt.Pattern, who, resp.code, resp.body)
			}
		}
	}
	if withID < 12 { // S1d's 4, the QR code, create, and S2a's 6 poll routes
		t.Errorf("%d routes with an {id}, want at least the 12 of S2a", withID)
	}
	// Ana's poll is still a draft at version 1, alone in the room: nothing opened, edited or copied it
	if got := e.poll(t, poll.ID); got.Status != store.PollDraft || got.Version != 1 || got.Question != "Which law?" {
		t.Errorf("another lecturer's requests changed the poll: %+v", got)
	}
	if list, err := e.db.ListPolls(tctx(t), room.ID); err != nil || len(list) != 1 {
		t.Errorf("the room has %d polls (%v), want Ana's one", len(list), err)
	}
	// An admin can act on the poll too.
	if resp := e.do(t, post("/host/polls/"+poll.ID+"/open", root, nil)); resp.code != http.StatusSeeOther || e.poll(t, poll.ID).Status != store.PollOpen {
		t.Errorf("an admin's open = %d, status %s", resp.code, e.poll(t, poll.ID).Status)
	}
	if got := e.room(t, room.ID); got.Title != "Ana's room" || got.Status != store.RoomOpen || got.Version != 1 {
		t.Errorf("another lecturer's requests changed the room: %+v", got)
	}
	if list := e.do(t, req{method: http.MethodGet, path: "/host", cookie: bo}); strings.Contains(list.body, room.ID) {
		t.Error("Bo's list shows Ana's room")
	}

	// Spec section 6: admins can reach every room.
	if resp := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + room.ID, cookie: root}); resp.code != http.StatusOK {
		t.Errorf("the panel for an admin = %d, want 200", resp.code)
	}
	if resp := e.do(t, post("/host/rooms/"+room.ID, root, form)); resp.code != http.StatusSeeOther || e.room(t, room.ID).Title != "Taken over" {
		t.Errorf("an admin's settings change = %d, title %q", resp.code, e.room(t, room.ID).Title)
	}
	if resp := e.do(t, post("/host/rooms/"+room.ID+"/archive", root, nil)); resp.code != http.StatusSeeOther {
		t.Errorf("an admin's archive = %d, want 303", resp.code)
	}
	var n int
	if err := e.db.Pool().QueryRow(tctx(t), "SELECT count(*) FROM audit_events WHERE action = 'room.archive' AND actor_user_id = $1",
		admin.ID).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d room.archive rows with the admin as actor (%v), want 1", n, err)
	}
}

// Plan S1d, check 4: the title saves and version goes up; a bad title is 422
// and changes nothing.
func TestRoomSettings(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	r := e.create(t, cookie, "Physics 101")

	resp := e.do(t, post("/host/rooms/"+r.ID, cookie, url.Values{"title": {"Physics 102"}}))
	if resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/host/rooms/"+r.ID {
		t.Fatalf("save = %d to %q: %s", resp.code, resp.header.Get("Location"), resp.body)
	}
	got := e.room(t, r.ID)
	if got.Title != "Physics 102" || got.Version != 2 {
		t.Errorf("after save: %+v", got)
	}

	for name, form := range map[string]url.Values{
		"empty title": {"title": {""}},
	} {
		if resp := e.do(t, post("/host/rooms/"+r.ID, cookie, form)); resp.code != http.StatusUnprocessableEntity || !strings.Contains(resp.body, `class="error"`) {
			t.Errorf("%s = %d, want 422 with the error", name, resp.code)
		}
	}
	if got := e.room(t, r.ID); got.Title != "Physics 102" || got.Version != 2 {
		t.Errorf("a refused form changed the room: %+v", got)
	}
}

// Plan S1d, checks 5 and 7: close once, archive once; an archived room is
// read only and its code is free.
func TestCloseAndArchive(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ana := e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	r := e.create(t, cookie, "Physics 101")

	if resp := e.do(t, post("/host/rooms/"+r.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatalf("close = %d", resp.code)
	}
	if got := e.room(t, r.ID); got.Status != store.RoomClosed || got.ClosedAt == nil || got.Version != 2 {
		t.Errorf("after close: %+v", got)
	}
	if resp := e.do(t, post("/host/rooms/"+r.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Errorf("closing again = %d, want 303", resp.code)
	}
	if got := e.room(t, r.ID); got.Version != 2 {
		t.Errorf("closing twice moved the version to %d, want 2", got.Version)
	}
	// Review, finding 5: a closed room's title doesn't change (D-071).
	if resp := e.do(t, post("/host/rooms/"+r.ID, cookie, url.Values{"title": {"Renamed"}})); resp.code != http.StatusConflict ||
		!strings.Contains(resp.body, "closed") || e.room(t, r.ID).Title != "Physics 101" {
		t.Errorf("save on a closed room = %d; want 409 saying it's closed, and no change", resp.code)
	}
	if panel := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + r.ID, cookie: cookie}); strings.Contains(panel.body, `action="/host/rooms/`+r.ID+`"`) ||
		!strings.Contains(panel.body, `action="/host/rooms/`+r.ID+`/archive"`) {
		t.Error("a closed room's panel offers settings, or no archive")
	}

	if resp := e.do(t, post("/host/rooms/"+r.ID+"/archive", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Fatalf("archive = %d", resp.code)
	}
	if got := e.room(t, r.ID); got.Status != store.RoomArchived || got.Version != 3 {
		t.Errorf("after archive: %+v", got)
	}
	panel := e.do(t, req{method: http.MethodGet, path: "/host/rooms/" + r.ID, cookie: cookie})
	if panel.code != http.StatusOK || !strings.Contains(panel.body, "archived") || strings.Contains(panel.body, `action="/host/rooms/`+r.ID+`"`) {
		t.Errorf("the archived room's panel = %d; want it read only", panel.code)
	}
	// Review, finding 8: the freed code may belong to another room by now.
	if strings.Contains(panel.body, r.Code) || strings.Contains(panel.body, "/r/") {
		t.Error("the archived room's panel still shows its code or join link")
	}
	for name, path := range map[string]string{"save": "/host/rooms/" + r.ID, "close": "/host/rooms/" + r.ID + "/close"} {
		if resp := e.do(t, post(path, cookie, url.Values{"title": {"x"}})); resp.code != http.StatusConflict ||
			!strings.Contains(resp.body, "archived") {
			t.Errorf("%s on an archived room = %d, want 409 saying it's archived", name, resp.code)
		}
	}
	if resp := e.do(t, post("/host/rooms/"+r.ID+"/archive", cookie, nil)); resp.code != http.StatusSeeOther {
		t.Errorf("archiving again = %d, want 303", resp.code)
	}
	var n int
	if err := e.db.Pool().QueryRow(tctx(t), "SELECT count(*) FROM audit_events WHERE action = 'room.archive' AND actor_user_id = $1 AND target = $2",
		ana.ID, "room:"+r.ID).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d room.archive rows (%v), want 1", n, err)
	}
	reused, err := e.db.CreateRoom(tctx(t), store.NewRoom{OwnerID: ana.ID, Title: "Reused"}, func() string { return r.Code })
	if err != nil || reused.Code != r.Code {
		t.Errorf("the archived room's code isn't free: %v", err)
	}

	open := e.create(t, cookie, "Archived while open")
	e.do(t, post("/host/rooms/"+open.ID+"/archive", cookie, nil))
	if got := e.room(t, open.ID); got.Status != store.RoomArchived || got.ClosedAt == nil {
		t.Errorf("archiving an open room: %+v; want archived, with closed_at", got)
	}
}

// Plan S1d, check 6 (D-072): lecturers see their own rooms; admins see every
// room with its owner; archived rooms have their own section.
func TestRoomsList(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	e.user(t, "bo@example.org", "Bo", store.RoleLecturer)
	e.user(t, "root@example.org", "Root", store.RoleAdmin)
	ana, bo, root := e.signIn(t, "ana@example.org"), e.signIn(t, "bo@example.org"), e.signIn(t, "root@example.org")
	anas := e.create(t, ana, "Ana's open room")
	old := e.create(t, ana, "Ana's archived room")
	e.do(t, post("/host/rooms/"+old.ID+"/archive", ana, nil))
	bos := e.create(t, bo, "Bo's room")

	list := e.do(t, req{method: http.MethodGet, path: "/host", cookie: ana}).body
	active, archived, _ := strings.Cut(list, `<details class="archived">`)
	if !strings.Contains(active, anas.ID) || strings.Contains(active, old.ID) || !strings.Contains(archived, old.ID) {
		t.Error("Ana's list doesn't put the open room above and the archived one in its section")
	}
	if strings.Contains(archived, old.Code) {
		t.Error("the archived section shows a freed code")
	}
	if strings.Contains(list, bos.ID) || strings.Contains(list, ">Owner<") {
		t.Error("a lecturer's list shows another's room or the owner column")
	}
	all := e.do(t, req{method: http.MethodGet, path: "/host", cookie: root}).body
	for _, want := range []string{anas.ID, bos.ID, ">Owner<", "<td>Bo</td>", "<h1>Rooms</h1>"} {
		if !strings.Contains(all, want) {
			t.Errorf("an admin's list lacks %q", want)
		}
	}
}

// Plan S1d, check 8: 60 /host POSTs per minute per user.
func TestHostWriteLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", "Ana", store.RoleLecturer)
	cookie := e.signIn(t, "ana@example.org")
	freshMinute(t)
	r := e.create(t, cookie, "Physics 101") // the first of 60
	for i := range 59 {
		if resp := e.do(t, post("/host/rooms/"+r.ID+"/close", cookie, nil)); resp.code != http.StatusSeeOther {
			t.Fatalf("POST %d = %d, want 303", i+2, resp.code)
		}
	}
	resp := e.do(t, post("/host/rooms/"+r.ID+"/close", cookie, nil))
	if resp.code != http.StatusTooManyRequests || resp.header.Get("Retry-After") == "" {
		t.Errorf("61st POST in a minute = %d, Retry-After %q; want 429 with one", resp.code, resp.header.Get("Retry-After"))
	}
	if got := counter(t, e.metrics.RateLimitRejections.WithLabelValues(rooms.HostWriteLimit.Scope)); got != 1 {
		t.Errorf("glas_ratelimit_rejections_total{scope=host_write} = %v, want 1", got)
	}
}

// freshMinute waits for the next minute when less than 10 s of this one are
// left: kv.Limiter counts in fixed windows on the Unix minute, and a run that
// straddled two would see a fresh count (review, finding 11).
func freshMinute(t *testing.T) {
	t.Helper()
	if left := time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)); left < 10*time.Second {
		time.Sleep(left + 100*time.Millisecond)
	}
}
