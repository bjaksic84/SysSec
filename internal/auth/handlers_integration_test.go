//go:build integration

package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/testenv"
	"github.com/bjaksic84/glas/internal/version"
	"github.com/bjaksic84/glas/internal/web"
	"github.com/bjaksic84/glas/migrations"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	a       *Auth
	db      *store.DB
	kv      *kv.Client
	prefix  string
	hasher  *Hasher
	metrics *metrics.Metrics
	log     *syncBuffer
	mux     *http.ServeMux
}

var testParams = Params{Memory: 64, Time: 2, Threads: 1}

func newEnv(t *testing.T, tweak ...func(*Options)) *env {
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
	c, prefix := valkey(t)

	e := &env{db: db, kv: c, prefix: prefix, log: &syncBuffer{}, metrics: metrics.New(version.Info{})}
	e.hasher, err = NewHasher(testParams)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewJSONHandler(e.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pages, err := web.New(web.Options{Version: "1.2.3", Hostname: "test", Accent: "#2563eb", Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	o := Options{
		DB:             db,
		Sessions:       NewSessions(c, 12*time.Hour),
		Limiter:        kv.NewLimiter(c, []byte(strings.Repeat("s", 32))),
		Hasher:         e.hasher,
		Pages:          pages,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Metrics:        e.metrics,
		Logger:         logger,
	}
	for _, f := range tweak {
		f(&o)
	}
	e.a, err = New(o)
	if err != nil {
		t.Fatal(err)
	}
	e.mux = http.NewServeMux()
	e.mux.Handle("GET /login", e.a.LoginPage())
	e.mux.Handle("POST /login", e.a.Login())
	e.mux.Handle("POST /logout", e.a.Logout())
	e.mux.Handle("GET /host", e.a.RequireUser(signedInPage(pages)))
	return e
}

// signedInPage stands in for the rooms list at /host, which lives in
// internal/rooms since S1d.
func signedInPage(p *web.Pages) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _ := UserFrom(r.Context())
		p.Render(w, r, http.StatusOK, "host", ViewUser(u), nil)
	})
}

func (e *env) user(t *testing.T, email, password, role string) store.User {
	t.Helper()
	h := e.hasher.Hash(password)
	u, err := e.db.CreateUser(tctx(t), store.NewUser{Email: email, PasswordHash: h, Role: role, DisplayName: "Ana"},
		store.AuditEvent{Action: "user.create"})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

type req struct {
	method, path string
	form         url.Values
	cookie       string // the session token, if any
	peer         string // RemoteAddr; default 203.0.113.7:51234
	xff          string
	json         bool
}

// res is a response, read in full.
type res struct {
	code    int
	header  http.Header
	body    string
	cookies []*http.Cookie
}

func (e *env) do(t *testing.T, r req) res {
	t.Helper()
	var body io.Reader
	if r.form != nil {
		body = strings.NewReader(r.form.Encode())
	}
	hr := httptest.NewRequestWithContext(tctx(t), r.method, r.path, body)
	if r.form != nil {
		hr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	hr.RemoteAddr = "203.0.113.7:51234"
	if r.peer != "" {
		hr.RemoteAddr = r.peer
	}
	if r.xff != "" {
		hr.Header.Set("X-Forwarded-For", r.xff)
	}
	if r.cookie != "" {
		hr.AddCookie(&http.Cookie{Name: CookieName, Value: r.cookie})
	}
	if r.json {
		hr.Header.Set("Accept", "application/json")
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, hr)
	resp := rec.Result()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res{resp.StatusCode, resp.Header, string(b), resp.Cookies()}
}

func login(email, password string) req {
	return req{method: http.MethodPost, path: "/login", form: url.Values{"email": {email}, "password": {password}}}
}

func sessionToken(r res) string {
	for _, c := range r.cookies {
		if c.Name == CookieName && c.MaxAge >= 0 {
			return c.Value
		}
	}
	return ""
}

func (e *env) audits(t *testing.T) []string {
	t.Helper()
	rows, err := e.db.Pool().Query(tctx(t), `SELECT action || ' actor=' || coalesce(actor_user_id::text, '') ||
		' target=' || coalesce(target, '') || ' meta=' || meta::text FROM audit_events WHERE action LIKE 'login.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

const pw = "correct horse battery staple"

func counter(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// Plan S1b, check 2: a successful login.
func TestLoginSucceeds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user(t, "ana@example.org", pw, store.RoleLecturer)

	resp := e.do(t, login("  ANA@example.org ", pw))
	if resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/host" {
		t.Fatalf("login = %d to %q, want 303 to /host:\n%s", resp.code, resp.header.Get("Location"), resp.body)
	}
	// Spec section 7: __Host-glas_session, Secure, HttpOnly, SameSite=Lax,
	// Path=/; no Domain and no Max-Age (D-049).
	token := sessionToken(resp)
	var set []string
	for _, h := range resp.header.Values("Set-Cookie") {
		if strings.HasPrefix(h, CookieName+"=") {
			set = append(set, h)
		}
	}
	if want := CookieName + "=" + token + "; Path=/; HttpOnly; Secure; SameSite=Lax"; len(set) != 1 || set[0] != want {
		t.Errorf("session Set-Cookie = %q, want one: %q", set, want)
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != 32 {
		t.Fatalf("token isn't 32 bytes of base64url")
	}
	sum := sha256.Sum256(raw)
	if ttl := e.kv.Redis().PTTL(tctx(t), e.prefix+"auth:"+hex.EncodeToString(sum[:])).Val(); ttl <= 11*time.Hour || ttl > 12*time.Hour {
		t.Errorf("session TTL = %v, want about 12h", ttl)
	}
	if got := e.audits(t); len(got) != 1 || !strings.HasPrefix(got[0], "login.success actor="+u.ID+" target=user:"+u.ID) {
		t.Errorf("audit = %q, want one login.success by the user", got)
	}

	page := e.do(t, req{method: http.MethodGet, path: "/host", cookie: token})
	if b := page.body; page.code != http.StatusOK || !strings.Contains(b, "Signed in as Ana") {
		t.Errorf("GET /host with the cookie = %d, want 200 with the user's name", page.code)
	}
	// Signed in, the login page sends you on.
	if again := e.do(t, req{method: http.MethodGet, path: "/login", cookie: token}); again.code != http.StatusSeeOther ||
		again.header.Get("Location") != "/host" {
		t.Errorf("GET /login signed in = %d to %q, want 303 to /host", again.code, again.header.Get("Location"))
	}
}

// Plan S1b, check 3: an unknown email and a wrong password look the same,
// cost one argon2id each, and are both audited, without the unknown email.
func TestLoginFailuresLookAlike(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user(t, "ana@example.org", pw, store.RoleLecturer)

	attempt := func(email, password string) (int, string) {
		before := e.hasher.Hashes()
		resp := e.do(t, login(email, password))
		if n := e.hasher.Hashes() - before; n != 1 {
			t.Errorf("%s: %d argon2id runs, want 1", email, n)
		}
		if sessionToken(resp) != "" {
			t.Errorf("%s: a failed login set a session cookie", email)
		}
		return resp.code, strings.ReplaceAll(resp.body, email, "EMAIL")
	}
	codeUnknown, bodyUnknown := attempt("nobody-at-all@example.org", pw)
	codeWrong, bodyWrong := attempt("ana@example.org", "not the right password")
	if codeUnknown != http.StatusUnauthorized || codeWrong != codeUnknown {
		t.Errorf("statuses %d, %d; want 401 for both", codeUnknown, codeWrong)
	}
	if bodyUnknown != bodyWrong {
		t.Error("the two failures answer with different pages")
	}
	if !strings.Contains(bodyWrong, "That email and password don&#39;t match an account") {
		t.Error("the failure page lacks the one message")
	}

	got := e.audits(t)
	want := []string{
		`login.failure actor= target= meta={"reason": "unknown_email"}`,
		`login.failure actor= target=user:` + u.ID + ` meta={"reason": "wrong_password"}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audit rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var all string
	if err := e.db.Pool().QueryRow(tctx(t), "SELECT coalesce(string_agg(t::text, ' '), '') FROM audit_events t").Scan(&all); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(all, "nobody-at-all") || strings.Contains(all, pw) {
		t.Error("the audit table holds the unknown email or a password")
	}
}

// Plan S1b, check 4: 5 failures per 15 min per email (spec section 7).
func TestLoginRateLimitPerEmail(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	e.user(t, "bo@example.org", pw, store.RoleLecturer)
	for i := range 5 {
		if resp := e.do(t, login("ana@example.org", "wrong password number "+strconv.Itoa(i))); resp.code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i+1, resp.code)
		}
	}
	before := e.hasher.Hashes()
	resp := e.do(t, login("ANA@example.org", pw)) // the right password, in another case
	retry, _ := strconv.Atoi(resp.header.Get("Retry-After"))
	if resp.code != http.StatusTooManyRequests || retry < 1 || retry > 900 || sessionToken(resp) != "" {
		t.Errorf("6th attempt = %d, Retry-After %q, cookie %v; want 429, 1 to 900, no cookie",
			resp.code, resp.header.Get("Retry-After"), sessionToken(resp) != "")
	}
	if e.hasher.Hashes() != before {
		t.Error("a limited attempt ran argon2id; the limit must come first")
	}
	if resp := e.do(t, login("bo@example.org", pw)); resp.code != http.StatusSeeOther {
		t.Errorf("another email = %d, want 303: the limit is per email", resp.code)
	}
	if n := counter(t, e.metrics.RateLimitRejections.WithLabelValues("login_email")); n != 1 {
		t.Errorf("glas_ratelimit_rejections_total{scope=login_email} = %v, want 1", n)
	}
	if n := len(e.audits(t)); n != 6 {
		t.Errorf("%d login audit rows, want 6: five failures and bo's success, and none for the limited attempt", n)
	}
}

// Plan S1b, check 4: 50 attempts per 15 min per IP, with the IP taken from
// X-Forwarded-For only behind a trusted proxy (spec section 7).
func TestLoginRateLimitPerIP(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	attempt := func(i int, peer, xff string) res {
		r := login(fmt.Sprintf("someone-%d@example.org", i), "wrong password here")
		r.peer, r.xff = peer, xff
		return e.do(t, r)
	}
	// An untrusted peer can't escape its limit with a forged header.
	for i := range 50 {
		if resp := attempt(i, "203.0.113.7:4000", fmt.Sprintf("198.51.100.%d", i)); resp.code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", i+1, resp.code)
		}
	}
	if resp := attempt(50, "203.0.113.7:4000", "198.51.100.200"); resp.code != http.StatusTooManyRequests {
		t.Errorf("51st attempt from one IP = %d, want 429", resp.code)
	}
	r := login("ana@example.org", pw)
	r.peer = "203.0.113.7:4001"
	if resp := e.do(t, r); resp.code != http.StatusTooManyRequests {
		t.Errorf("the right password from the limited IP = %d, want 429", resp.code)
	}
	if n := counter(t, e.metrics.RateLimitRejections.WithLabelValues("login_ip")); n != 2 {
		t.Errorf("glas_ratelimit_rejections_total{scope=login_ip} = %v, want 2", n)
	}

	// Behind the trusted proxy, each forwarded client has its own count.
	for i := range 60 {
		if resp := attempt(100+i, "127.0.0.1:5000", fmt.Sprintf("198.51.100.%d", i)); resp.code != http.StatusUnauthorized {
			t.Fatalf("proxied attempt %d = %d, want 401", i+1, resp.code)
		}
	}
}

// Plan S1b, check 5: the session middleware, logout, and a disabled user.
func TestSessionsAndLogout(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)

	if resp := e.do(t, req{method: http.MethodGet, path: "/host"}); resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/login" {
		t.Errorf("GET /host signed out = %d to %q, want 303 to /login", resp.code, resp.header.Get("Location"))
	}
	resp := e.do(t, req{method: http.MethodGet, path: "/host", json: true})
	if b := resp.body; resp.code != http.StatusUnauthorized || !strings.Contains(b, `"code":"signed_out"`) {
		t.Errorf("JSON GET /host signed out = %d %s, want 401 signed_out", resp.code, b)
	}
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: "made-up"}); resp.code != http.StatusSeeOther {
		t.Errorf("GET /host with a made-up cookie = %d, want 303", resp.code)
	}

	// Logout ends the session; the old cookie no longer works.
	token := sessionToken(e.do(t, login("ana@example.org", pw)))
	resp = e.do(t, req{method: http.MethodPost, path: "/logout", cookie: token})
	if resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/login" {
		t.Errorf("logout = %d to %q, want 303 to /login", resp.code, resp.header.Get("Location"))
	}
	if set := resp.header.Get("Set-Cookie"); !strings.HasPrefix(set, CookieName+"=;") || !strings.Contains(set, "Max-Age=0") {
		t.Errorf("logout Set-Cookie = %q, want the cookie cleared", set)
	}
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: token}); resp.code != http.StatusSeeOther {
		t.Errorf("the old cookie after logout = %d, want 303 to /login", resp.code)
	}
}

// Plan S1b, check 7: no password, token, email or client IP in the log, over
// failures, a success, a page and a logout (spec sections 7 and 8).
func TestNothingPersonalInTheLog(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	r := login("ana@example.org", "a wrong password, logged?")
	r.peer, r.xff = "127.0.0.1:6000", "198.51.100.77"
	e.do(t, r)
	e.do(t, login("nobody@example.org", pw))
	signedIn := e.do(t, login("ana@example.org", pw))
	token := sessionToken(signedIn)
	e.do(t, req{method: http.MethodGet, path: "/host", cookie: token})
	e.do(t, req{method: http.MethodPost, path: "/logout", cookie: token})

	// Labels, not values: a failure must not print the secret it found.
	out := strings.ToLower(e.log.String())
	for label, s := range map[string]string{
		"the password": pw, "a wrong password": "a wrong password", "the session token": token,
		"an email": "ana@example.org", "an unknown email": "nobody@example.org",
		"a forwarded client IP": "198.51.100.77", "the peer IP": "203.0.113.7",
	} {
		if s != "" && strings.Contains(out, strings.ToLower(s)) {
			t.Errorf("the log contains %s", label)
		}
	}
}

// A successful login runs argon2id once (D-050).
func TestLoginHashesOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	before := e.hasher.Hashes()
	if resp := e.do(t, login("ana@example.org", pw)); resp.code != http.StatusSeeOther {
		t.Fatalf("login = %d", resp.code)
	}
	if n := e.hasher.Hashes() - before; n != 1 {
		t.Errorf("a login with a current hash ran argon2id %d times, want 1", n)
	}
}

// The per-email limit holds under concurrency: 20 attempts at once may check
// at most 5 passwords. Counting only after argon2id let every attempt in
// flight through (S1b review, finding 1).
func TestLoginRateLimitPerEmailUnderConcurrency(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	before := e.hasher.Hashes()
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := range 20 {
		wg.Go(func() {
			r := login("ana@example.org", "wrong password number "+strconv.Itoa(i))
			r.peer = fmt.Sprintf("203.0.113.%d:4000", i+1) // the IP limit stays out of it
			resp := e.do(t, r)
			mu.Lock()
			codes[resp.code]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if n := e.hasher.Hashes() - before; n > 5 {
		t.Errorf("20 concurrent attempts ran argon2id %d times; the email limit allows 5", n)
	}
	if codes[http.StatusUnauthorized] > 5 || codes[http.StatusTooManyRequests] < 15 {
		t.Errorf("status counts %v; want at most five 401s and the rest 429", codes)
	}
}

// An over-long password for a real account is a wrong password for that
// account, not an unknown email, and still costs one argon2id (S1b review,
// finding 7).
func TestLoginWithAnOverlongPassword(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user(t, "ana@example.org", pw, store.RoleLecturer)
	before := e.hasher.Hashes()
	if resp := e.do(t, login("ana@example.org", strings.Repeat("x", MaxPasswordLen+1))); resp.code != http.StatusUnauthorized {
		t.Errorf("over-long password = %d, want 401", resp.code)
	}
	if n := e.hasher.Hashes() - before; n != 1 {
		t.Errorf("ran argon2id %d times, want 1", n)
	}
	if got := e.audits(t); len(got) != 1 || got[0] != `login.failure actor= target=user:`+u.ID+` meta={"reason": "wrong_password"}` {
		t.Errorf("audit = %q", got)
	}
}

// Signing in again in the same browser ends the session it had (S1b review,
// finding 7).
func TestLoginEndsTheBrowsersEarlierSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	first := sessionToken(e.do(t, login("ana@example.org", pw)))
	again := login("ana@example.org", pw)
	again.cookie = first
	second := sessionToken(e.do(t, again))
	if second == "" || second == first {
		t.Fatal("the second login didn't start a new session")
	}
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: first}); resp.code != http.StatusSeeOther {
		t.Errorf("the earlier session after a new login = %d, want 303: it should have ended", resp.code)
	}
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: second}); resp.code != http.StatusOK {
		t.Errorf("the new session = %d, want 200", resp.code)
	}
}

// Signed-in pages and the login page are never stored, so the Back button
// after a logout on a shared computer shows nothing (S1b review, finding 7).
func TestAuthPagesAreNotStored(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	token := sessionToken(e.do(t, login("ana@example.org", pw)))
	for name, r := range map[string]req{
		"GET /login":         {method: http.MethodGet, path: "/login"},
		"failed POST /login": login("ana@example.org", "not the right password"),
		"GET /host":          {method: http.MethodGet, path: "/host", cookie: token},
	} {
		if got := e.do(t, r).header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", name, got)
		}
	}
}

// D-058: on a loopback http:// public URL the cookies are glas_session and
// glas_device, without Secure, so Safari keeps them during make run.
func TestPlainCookiesOnLoopbackHTTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(o *Options) { o.PlainCookies = true })
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	resp := e.do(t, login("ana@example.org", pw))
	var session string
	for _, h := range resp.header.Values("Set-Cookie") {
		switch {
		case strings.HasPrefix(h, PlainCookieName+"="):
			session = h
		case strings.HasPrefix(h, "__Host-"):
			t.Errorf("a __Host- cookie on loopback http: %q", h)
		}
	}
	if !strings.HasSuffix(session, "; Path=/; HttpOnly; SameSite=Lax") || strings.Contains(session, "Secure") {
		t.Errorf("session Set-Cookie = %q, want glas_session without Secure", session)
	}
	token := strings.TrimPrefix(strings.SplitN(session, ";", 2)[0], PlainCookieName+"=")
	hr := httptest.NewRequestWithContext(tctx(t), http.MethodGet, "/host", nil)
	hr.RemoteAddr = "203.0.113.7:51234"
	hr.AddCookie(&http.Cookie{Name: PlainCookieName, Value: token})
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, hr)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /host with glas_session = %d, want 200", rec.Code)
	}

	// Signing out clears glas_session, and the old value no longer works.
	out := httptest.NewRequestWithContext(tctx(t), http.MethodPost, "/logout", nil)
	out.RemoteAddr = "203.0.113.7:51234"
	out.AddCookie(&http.Cookie{Name: PlainCookieName, Value: token})
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, out)
	if set := rec.Header().Get("Set-Cookie"); rec.Code != http.StatusSeeOther || !strings.HasPrefix(set, PlainCookieName+"=;") ||
		!strings.Contains(set, "Max-Age=0") || strings.Contains(set, "Secure") {
		t.Errorf("logout = %d, Set-Cookie %q; want 303 clearing glas_session", rec.Code, set)
	}
	hr = httptest.NewRequestWithContext(tctx(t), http.MethodGet, "/host", nil)
	hr.RemoteAddr = "203.0.113.7:51234"
	hr.AddCookie(&http.Cookie{Name: PlainCookieName, Value: token})
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, hr)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("GET /host with the old glas_session after logout = %d, want 303", rec.Code)
	}
}
