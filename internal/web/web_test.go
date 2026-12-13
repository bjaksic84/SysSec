package web

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func newPages(t *testing.T, accent string) *Pages {
	t.Helper()
	p, err := New(Options{
		Version:  "1.2.3",
		Hostname: "glas-7d9f8c-x2x4q",
		Accent:   accent,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func serve(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

var cssLink = regexp.MustCompile(`<link rel="stylesheet" href="(/static/glas\.css\?v=([0-9a-f]+))">`)

func TestHomePage(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	rec := serve(p.Home(), http.MethodGet, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<html lang="en">`,
		`<form class="join" method="post" action="/join">`,
		`name="code"`,
		`maxlength="12"`, // spaces and hyphens are allowed; the server normalises (decision 9)
		`<button type="submit">Join</button>`,
		// Spec section 2: every footer shows the version, host and accent.
		`Version 1.2.3, served by glas-7d9f8c-x2x4q, accent`,
		`#2563eb`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("start page does not contain %q", want)
		}
	}
	if strings.Contains(body, "pattern=") {
		t.Error("the join form has a pattern, which refuses the spaces and hyphens the server removes (D-085)")
	}
	if !cssLink.MatchString(body) {
		t.Errorf("start page does not link the stylesheet with a content hash:\n%s", body)
	}
}

// The CSP allows no inline scripts or styles (spec section 7).
func TestPagesHaveNoInlineScriptsOrStyles(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	forbidden := map[string]*regexp.Regexp{
		"<style> element":   regexp.MustCompile(`(?i)<style[\s>]`),
		"style attribute":   regexp.MustCompile(`(?i)\sstyle\s*=`),
		"on… event handler": regexp.MustCompile(`(?i)\son[a-z]+\s*=`),
		"javascript: URL":   regexp.MustCompile(`(?i)javascript:`),
	}
	scriptTag := regexp.MustCompile(`(?i)<script\b[^>]*>`)
	for _, page := range renderedPages(t, p) { // every template in pages, signed in and out
		name, body := page.name, page.body
		for what, re := range forbidden {
			if loc := re.FindStringIndex(body); loc != nil {
				t.Errorf("%s has a %s: %q", name, what, body[loc[0]:min(loc[1]+40, len(body))])
			}
		}
		for _, tag := range scriptTag.FindAllString(body, -1) {
			if !strings.Contains(tag, " src=") {
				t.Errorf("%s has an inline script: %q", name, tag)
			}
		}
	}
}

func cssOf(t *testing.T, p *Pages) (url, hash, css string, rec *httptest.ResponseRecorder) {
	t.Helper()
	m := cssLink.FindStringSubmatch(serve(p.Home(), http.MethodGet, "/").Body.String())
	if m == nil {
		t.Fatal("no stylesheet link on the start page")
	}
	rec = serve(p.Static(), http.MethodGet, m[1])
	return m[1], m[2], rec.Body.String(), rec
}

func TestCSSCarriesTheAccent(t *testing.T) {
	t.Parallel()
	_, _, css, rec := cssOf(t, newPages(t, "#2563eb"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/css; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if !strings.HasPrefix(css, ":root { --accent: #2563eb; }\n") {
		t.Errorf("CSS does not start with the accent rule:\n%.200s", css)
	}
	if !strings.Contains(css, "var(--accent)") {
		t.Error("the CSS never uses --accent")
	}
}

// The blue/green demo changes only version.Accent; the CSS and its URL must
// follow, so browsers never mix the two.
func TestAnotherAccentGivesOtherCSS(t *testing.T) {
	t.Parallel()
	_, blueHash, blue, _ := cssOf(t, newPages(t, "#2563eb"))
	_, greenHash, green, _ := cssOf(t, newPages(t, "#15803d"))
	if !strings.HasPrefix(green, ":root { --accent: #15803d; }") {
		t.Errorf("green CSS starts %.60q", green)
	}
	if blue == green || blueHash == greenHash {
		t.Error("a different accent gave the same CSS or the same hash")
	}
}

func TestStaticCaching(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	url, _, _, _ := cssOf(t, p)
	tests := []struct {
		name, target, want string
	}{
		{"the current hash", url, "public, max-age=31536000, immutable"},
		{"another version's hash", "/static/glas.css?v=000000000000", "no-cache"},
		{"no hash", "/static/glas.css", "no-cache"},
	}
	for _, tt := range tests {
		rec := serve(p.Static(), http.MethodGet, tt.target)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", tt.name, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != tt.want {
			t.Errorf("%s: Cache-Control = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestStaticRevalidates(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	rec := serve(p.Static(), http.MethodGet, "/static/glas.css")
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	req := httptest.NewRequest(http.MethodGet, "/static/glas.css", nil)
	req.Header.Set("If-None-Match", etag)
	again := httptest.NewRecorder()
	p.Static().ServeHTTP(again, req)
	if again.Code != http.StatusNotModified {
		t.Errorf("revalidation: status %d, want 304", again.Code)
	}
}

func TestStaticUnknownPaths(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	for _, target := range []string{"/static/", "/static/nope.css", "/static/../templates/layout.html", "/static/sub/glas.css"} {
		rec := serve(p.Static(), http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", target, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "{{") {
			t.Errorf("%s: served a template", target)
		}
	}
}

func TestNotFoundPage(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	rec := serve(p.NotFound(), http.MethodGet, "/no/such/page")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"There’s no page at this address", `href="/"`, "Version 1.2.3, served by glas-7d9f8c-x2x4q"} {
		if !strings.Contains(body, want) {
			t.Errorf("404 page does not contain %q", want)
		}
	}
}

func TestNewRejectsABadAccent(t *testing.T) {
	t.Parallel()
	for _, accent := range []string{"", "blue", "#2563eb; } body { display: none", "#25e"} {
		if _, err := New(Options{Accent: accent, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}); err == nil {
			t.Errorf("New accepted accent %q", accent)
		}
	}
}

type rendered struct{ name, body string }

// sampleData fills every field a page template reads.
var sampleData = map[string]any{"Email": "ana@example.org", "Error": "That email and password don't match an account",
	"Rooms": []RoomRow{{ID: "9a8b7c6d-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Title: "Physics 101", Code: "ABCDEF", Status: "open",
		Owner: "Ana", Created: "2026-11-05"}},
	"Archived": []RoomRow{{ID: "1a2b3c4d-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Title: "Last term", Code: "XYZ234", Status: "archived",
		Owner: "Ana", Created: "2026-03-01"}},
	"ShowOwner": true,
	"Title":     "Physics 102",
	"Room": RoomView{ID: "9a8b7c6d-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Title: "Physics 101", Code: "ABCDEF", Status: "open",
		Open: true},
	"Code":         "abc def", // the start page keeps a refused code
	"Participants": int64(14), // the panel's "14 joined"
	"Vote": &VoteForm{PollID: "3c4d5e6f-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Question: "Which units?", Multi: true, MaxChoices: 2,
		Options: []VoteOption{{ID: "5e6f7a8b-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Label: "Joule", Checked: true},
			{ID: "6f7a8b9c-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Label: "Watt"}}},
	"Mine": "Joule and Watt",
	"Shown": &PollRow{ID: "3c4d5e6f-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Question: "Which units?", Kind: "multi", Status: "open",
		Visibility: "live", MaxChoices: 2, Voters: 3, Results: []ResultRow{{Label: "Joule", Count: 2, Percent: 67}, {Label: "Watt", Count: 1, Percent: 33}}},
	"Note":    "Results appear when the poll closes.",
	"Live":    true, // so the participant page loads its script (D-102)
	"JoinURL": "https://glas.example.org/r/ABCDEF",
	"Polls": []PollRow{
		{ID: "2b3c4d5e-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Question: "Which law?", Kind: "single", Status: "draft", Visibility: "live", MaxChoices: 1, First: true},
		{ID: "3c4d5e6f-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Question: "Which units?", Kind: "multi", Status: "open", Visibility: "after_close", MaxChoices: 2,
			Voters: 3, Results: []ResultRow{{Label: "Joule", Count: 2, Percent: 67}, {Label: "Watt", Count: 1, Percent: 33}}},
		{ID: "4d5e6f7a-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Question: "Ready?", Kind: "single", Status: "closed", Visibility: "hidden", MaxChoices: 1,
			Voters: 1, Results: []ResultRow{{Label: "Yes", Count: 1, Percent: 100}, {Label: "No"}}, Last: true},
	},
	"OpenQuestion": "Which units?",
	"OpenNumber":   2,
	"Poll":         PollRow{ID: "2b3c4d5e-4b3a-4c5d-8e6f-0a1b2c3d4e5f", Question: "Which law?", Kind: "single", Status: "draft", Visibility: "live", MaxChoices: 1},
	"Draft":        NewPollForm("Which law?", "multi", "after_close", 2, []string{"Newton", "Hooke"}),
	"Editable":     true,
}

// renderedPages renders every page in pages, signed out and signed in, so the
// checks above cover pages added later without a change here.
func renderedPages(t *testing.T, p *Pages) []rendered {
	t.Helper()
	var out []rendered
	for _, name := range pages {
		for _, user := range []*User{nil, {Name: "Ana"}} {
			rec := httptest.NewRecorder()
			p.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), http.StatusOK, name, user, sampleData)
			if rec.Code != http.StatusOK {
				t.Fatalf("Render(%s) = %d: %s", name, rec.Code, rec.Body.String())
			}
			label := name + ", signed out"
			if user != nil {
				label = name + ", signed in"
			}
			out = append(out, rendered{label, rec.Body.String()})
		}
	}
	if len(out) < 2*4 {
		t.Fatalf("rendered %d pages; want home, notfound, login and host, signed in and out", len(out))
	}
	return out
}

// Signed in, the header names the user and has a sign-out button, a form
// that POSTs to /logout (D-049). Signed out, it has neither.
func TestLayoutShowsTheSignedInUser(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	in := httptest.NewRecorder()
	p.Render(in, httptest.NewRequest(http.MethodGet, "/host", nil), http.StatusOK, "host", &User{Name: "Ana <script>"}, nil)
	for _, want := range []string{
		`Signed in as Ana &lt;script&gt;`,
		`<form class="signout" method="post" action="/logout">`,
		`<button class="link" type="submit">Sign out</button>`,
		`<body class="wide">`,
	} {
		if !strings.Contains(in.Body.String(), want) {
			t.Errorf("signed-in host page lacks %q", want)
		}
	}
	out := serve(p.Home(), http.MethodGet, "/").Body.String()
	if strings.Contains(out, "Signed in") || strings.Contains(out, "/logout") || strings.Contains(out, `class="wide"`) {
		t.Error("the signed-out start page shows a session or the wide layout")
	}
}

func TestLoginPage(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	rec := httptest.NewRecorder()
	p.Render(rec, httptest.NewRequest(http.MethodGet, "/login", nil), http.StatusUnauthorized, "login", nil,
		LoginPage{Email: "ana@example.org", Error: "That email and password don't match an account"})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want the one passed in", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<title>Sign in – Glas</title>`,
		`<form class="stack" method="post" action="/login">`,
		`name="email" type="email" required autocomplete="username" maxlength="254" value="ana@example.org"`,
		`name="password" type="password" required autocomplete="current-password" maxlength="128"`,
		`<p class="error" role="alert">That email and password don&#39;t match an account</p>`,
		`<button type="submit">Sign in</button>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("login page lacks %q", want)
		}
	}
	// A password is never written back into the page.
	if strings.Contains(body, `type="password" value=`) {
		t.Error("the password field has a value")
	}
}

// A page rendered for a signed-in user is never stored; other pages
// revalidate. A Cache-Control the handler set is kept.
func TestRenderCaching(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	cc := func(user *User, preset string) string {
		rec := httptest.NewRecorder()
		if preset != "" {
			rec.Header().Set("Cache-Control", preset)
		}
		p.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), http.StatusOK, "host", user, nil)
		return rec.Header().Get("Cache-Control")
	}
	if got := cc(&User{Name: "Ana"}, ""); got != "no-store" {
		t.Errorf("signed in: Cache-Control = %q, want no-store", got)
	}
	if got := cc(nil, ""); got != "no-cache" {
		t.Errorf("signed out: Cache-Control = %q, want no-cache", got)
	}
	if got := cc(nil, "no-store"); got != "no-store" {
		t.Errorf("preset no-store was replaced with %q", got)
	}
}

// Signed-in pages load session.js, which reloads a page the browser restores
// from its back/forward cache: after a sign-out, Safari's Back otherwise showed
// the signed-in page from that cache (D-059). Signed-out pages need none.
func TestSignedInPagesLoadSessionJS(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	script := regexp.MustCompile(`<script src="(/static/session\.js\?v=[0-9a-f]+)" defer></script>`)
	in := httptest.NewRecorder()
	p.Render(in, httptest.NewRequest(http.MethodGet, "/host", nil), http.StatusOK, "host", &User{Name: "Ana"}, nil)
	m := script.FindStringSubmatch(in.Body.String())
	if m == nil {
		t.Fatal("the signed-in page doesn't load session.js")
	}
	if script.MatchString(serve(p.Home(), http.MethodGet, "/").Body.String()) {
		t.Error("the signed-out start page loads session.js")
	}
	rec := serve(p.Static(), http.MethodGet, m[1])
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/javascript; charset=utf-8" ||
		!strings.Contains(rec.Body.String(), `addEventListener("pageshow"`) || !strings.Contains(rec.Body.String(), "event.persisted") {
		t.Errorf("GET %s = %d %q:\n%s", m[1], rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
}

// D-151: no page loads a script but session.js; the pages reload with
// <meta http-equiv="refresh"> instead.
func TestOnlySessionJSLoads(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	script := regexp.MustCompile(`<script src="/static/([a-z.]+)\?v=[0-9a-f]+" defer></script>`)
	for _, page := range renderedPages(t, p) {
		for _, m := range script.FindAllStringSubmatch(page.body, -1) {
			if m[1] != "session.js" {
				t.Errorf("%s loads %s", page.name, m[1])
			}
		}
	}
}

// D-151: an open room's participant page reloads every 5 s, but not while
// the ballot form shows; a closed room's doesn't reload. The vote form
// posts to the ballot route and works without JavaScript.
func TestParticipantPageRefresh(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	render := func(page ParticipantPage) string {
		rec := httptest.NewRecorder()
		p.Render(rec, httptest.NewRequest(http.MethodGet, "/r/ABCDEF", nil), http.StatusOK, "participant", nil, page)
		return rec.Body.String()
	}
	const refresh = `<meta http-equiv="refresh" content="5; url=/r/ABCDEF">`
	const pollID = "3c4d5e6f-4b3a-4c5d-8e6f-0a1b2c3d4e5f"
	room := RoomView{Title: "Physics 101", Code: "ABCDEF", Status: "open", Open: true}
	shown := &PollRow{ID: pollID, Question: "Which law?", Status: "open", Visibility: "live"}
	voting := render(ParticipantPage{Room: room, Live: true, Shown: shown,
		Vote: &VoteForm{PollID: pollID, Question: "Which law?", Options: []VoteOption{{ID: "o1", Label: "Newton"}}}})
	for _, want := range []string{
		`<form class="vote" method="post" action="/r/ABCDEF/polls/` + pollID + `/ballot">`,
		`<button type="submit">Vote</button>`,
	} {
		if !strings.Contains(voting, want) {
			t.Errorf("the participant page lacks %s:\n%s", want, voting)
		}
	}
	if strings.Contains(voting, "http-equiv") {
		t.Error("the page reloads while its ballot form shows")
	}
	if voted := render(ParticipantPage{Room: room, Live: true, Shown: shown, Mine: "Newton"}); !strings.Contains(voted, refresh) {
		t.Errorf("after voting, the page doesn't reload every 5 s:\n%s", voted)
	}
	if idle := render(ParticipantPage{Room: room, Live: true}); !strings.Contains(idle, refresh) {
		t.Errorf("with no poll open, the page doesn't reload every 5 s:\n%s", idle)
	}
	ended := render(ParticipantPage{Room: RoomView{Title: "Physics 101", Code: "ABCDEF", Status: "closed"}, Ended: true})
	if !strings.Contains(ended, "This lecture has ended.") || strings.Contains(ended, "http-equiv") {
		t.Errorf("a closed room's page: want the ended text and no reload:\n%s", ended)
	}
}

// D-151: the panel has a Refresh link and links to the presenter view; it
// doesn't reload by itself, so a half-typed poll isn't lost. glas-loadgen
// reads the join code and each draft's open form, so both are pinned here.
func TestRoomPanelRefreshLink(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	const roomID, pollID, draftID = "9a8b7c6d-4b3a-4c5d-8e6f-0a1b2c3d4e5f", "3c4d5e6f-4b3a-4c5d-8e6f-0a1b2c3d4e5f",
		"4d5e6f7a-4b3a-4c5d-8e6f-0a1b2c3d4e5f"
	rec := httptest.NewRecorder()
	p.Render(rec, httptest.NewRequest(http.MethodGet, "/host/rooms/"+roomID, nil), http.StatusOK, "room", &User{Name: "Ana"},
		RoomPage{Room: RoomView{ID: roomID, Title: "Physics 101", Code: "ABCDEF", Status: "open", Open: true},
			Polls: []PollRow{{ID: pollID, Question: "Which units?", Kind: "single", Status: "open", Visibility: "hidden", MaxChoices: 1,
				Voters: 1, Results: []ResultRow{{Label: "Joule", Count: 1, Percent: 100}}},
				{ID: draftID, Question: "Ready?", Kind: "single", Status: "draft", Visibility: "live", MaxChoices: 1}}})
	body := rec.Body.String()
	for _, want := range []string{
		`<p class="joincode">ABCDEF</p>`,
		`<form method="post" action="/host/polls/` + draftID + `/open">`,
		`<a href="/host/rooms/` + roomID + `#polls">Refresh</a>`,
		`<section class="poll" id="poll-` + pollID + `">`,
		`<form method="post" action="/host/polls/` + pollID + `/close">`,
		`<a href="/host/rooms/` + roomID + `/present" target="_blank" rel="noopener">Presenter view</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the room panel lacks %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "http-equiv") {
		t.Error("the panel reloads by itself")
	}
}

// Plan S3d, check 2.3 (D-105, D-151): the presenter view shows the join
// code, the QR code and the join link, and reloads every 3 s only while the
// room is open.
func TestPresentPage(t *testing.T) {
	t.Parallel()
	p := newPages(t, "#2563eb")
	const roomID = "9a8b7c6d-4b3a-4c5d-8e6f-0a1b2c3d4e5f"
	render := func(page PresentPage) string {
		rec := httptest.NewRecorder()
		p.Render(rec, httptest.NewRequest(http.MethodGet, "/host/rooms/"+roomID+"/present", nil), http.StatusOK, "present", &User{Name: "Ana"}, page)
		return rec.Body.String()
	}
	open := PresentPage{Room: RoomView{ID: roomID, Title: "Physics 101", Code: "ABCDEF", Status: "open", Open: true},
		JoinURL: "https://glas.example.org/r/ABCDEF", Live: true}
	body := render(open)
	for _, want := range []string{
		`<meta http-equiv="refresh" content="3; url=/host/rooms/` + roomID + `/present">`,
		`<body class="present">`,
		`<h1>Physics 101</h1>`,
		`<p class="joincode">ABCDEF</p>`,
		`<img class="qr" src="/host/rooms/` + roomID + `/qr.png"`,
		`https://glas.example.org/r/ABCDEF`,
		`No poll is open right now.`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the presenter view lacks %s:\n%s", want, body)
		}
	}
	open.Live, open.Ended = false, true
	if body := render(open); strings.Contains(body, "http-equiv") || !strings.Contains(body, "This lecture has ended") {
		t.Errorf("a closed room's presenter view: want the ended text and no reload:\n%s", body)
	}
}
