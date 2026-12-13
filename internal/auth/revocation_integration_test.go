//go:build integration

package auth

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/store"
)

const newPw = "a new password the admin typed"

// reset does what glas admin reset-password does to the database.
func (e *env) reset(t *testing.T, email, password string) store.User {
	t.Helper()
	h := e.hasher.Hash(password)
	u, err := e.db.ResetPassword(tctx(t), email, h, store.AuditEvent{Action: "user.password_reset", Meta: map[string]string{"via": "cli"}})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (e *env) sessionKey(t *testing.T, token string) string {
	t.Helper()
	h, ok := tokenHash(token)
	if !ok {
		t.Fatal("not a session token")
	}
	return e.prefix + "auth:" + h
}

// Plan S1c, check 4: a reset ends every session at once, although nothing
// deleted them from Valkey; the old password stops working, the new one
// works.
func TestResetEndsSessionsAtOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	page := sessionToken(e.do(t, login("ana@example.org", pw)))
	live := sessionToken(e.do(t, login("ana@example.org", pw)))
	e.reset(t, "ana@example.org", newPw)

	for _, token := range []string{page, live} {
		if e.kv.Redis().Exists(tctx(t), e.sessionKey(t, token)).Val() != 1 {
			t.Fatal("a session is gone from Valkey before its next request; the test proves nothing")
		}
	}
	resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: page})
	if resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/login" {
		t.Errorf("GET /host after the reset = %d to %q, want 303 to /login", resp.code, resp.header.Get("Location"))
	}
	if e.kv.Redis().Exists(tctx(t), e.sessionKey(t, page)).Val() != 0 {
		t.Error("the revoked session's key survived its next request")
	}
	resp = e.do(t, req{method: http.MethodGet, path: "/host", cookie: live, json: true})
	if resp.code != http.StatusUnauthorized || !strings.Contains(resp.body, `"code":"signed_out"`) {
		t.Errorf("JSON GET /host after the reset = %d %s, want 401 signed_out", resp.code, resp.body)
	}
	if resp := e.do(t, req{method: http.MethodGet, path: "/login", cookie: live}); resp.code != http.StatusOK {
		t.Errorf("GET /login with a revoked session = %d, want the login page", resp.code)
	}

	if resp := e.do(t, login("ana@example.org", pw)); resp.code != http.StatusUnauthorized {
		t.Errorf("the old password after the reset = %d, want 401", resp.code)
	}
	token := sessionToken(e.do(t, login("ana@example.org", newPw)))
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: token}); resp.code != http.StatusOK {
		t.Errorf("GET /host with the new password's session = %d, want 200", resp.code)
	}
}

// Plan S1c, check 5: a login that read the user before a reset, and starts
// its session after it, carries the old stamp, and is refused. A comparison
// of the session's start with the reset's time would let it through.
func TestSessionCarriesTheStampItsLoginRead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	read, err := e.db.UserByEmail(tctx(t), "ana@example.org") // the login reads the user, verifies the old password…
	if err != nil {
		t.Fatal(err)
	}
	// …a reset lands while the login waits up to 10 s for a hash slot
	// (D-050), so the reset is 10 s old when the session starts.
	e.reset(t, "ana@example.org", newPw)
	if _, err := e.db.Pool().Exec(tctx(t), "UPDATE users SET sessions_valid_after = sessions_valid_after - interval '10 seconds' WHERE id = $1", read.ID); err != nil {
		t.Fatal(err)
	}
	after, err := e.db.UserByID(tctx(t), read.ID)
	if err != nil {
		t.Fatal(err)
	}
	late, err := e.a.o.Sessions.Create(tctx(t), read)
	if err != nil {
		t.Fatal(err)
	}
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: late}); resp.code != http.StatusSeeOther {
		t.Errorf("a session with the stamp from before the reset = %d, want 303 to /login", resp.code)
	}
	current, err := e.a.o.Sessions.Create(tctx(t), after)
	if err != nil {
		t.Fatal(err)
	}
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: current}); resp.code != http.StatusOK {
		t.Errorf("a session with the current stamp = %d, want 200", resp.code)
	}
}

// Plan S1c, check 6: sessions S1b wrote have no valid_after. They work until
// the user's first reset, so the deploy signs nobody out; then they end.
func TestSessionsWithoutAStamp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user(t, "ana@example.org", pw, store.RoleLecturer)

	raw := randomBytes(tokenBytes)
	old := base64.RawURLEncoding.EncodeToString(raw)
	key := e.prefix + "auth:" + hashToken(raw)
	r := e.kv.Redis()
	if err := r.HSet(tctx(t), key, "user_id", u.ID, "created_at", strconv.FormatInt(time.Now().Unix(), 10)).Err(); err != nil {
		t.Fatal(err)
	}
	r.Expire(tctx(t), key, time.Hour)
	r.SAdd(tctx(t), e.prefix+"auth:user:"+u.ID, hashToken(raw))
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: old}); resp.code != http.StatusOK {
		t.Errorf("an S1b session before any reset = %d, want 200", resp.code)
	}

	// A session for a user never reset carries no stamp either.
	fresh := sessionToken(e.do(t, login("ana@example.org", pw)))
	if r.HExists(tctx(t), e.sessionKey(t, fresh), "valid_after").Val() {
		t.Error("a session of a user never reset has valid_after")
	}

	after := e.reset(t, "ana@example.org", newPw)
	if resp := e.do(t, req{method: http.MethodGet, path: "/host", cookie: old}); resp.code != http.StatusSeeOther {
		t.Errorf("an S1b session after a reset = %d, want 303 to /login", resp.code)
	}
	token := sessionToken(e.do(t, login("ana@example.org", newPw)))
	want := strconv.FormatInt(after.SessionsValidAfter.UnixMicro(), 10)
	if got := r.HGet(tctx(t), e.sessionKey(t, token), "valid_after").Val(); got != want {
		t.Errorf("valid_after = %q, want the stamp in Unix microseconds, %q", got, want)
	}
}

// Review, finding 2: a login that read the user before a reset and finishes
// after it, with the old password, keeps nothing: its session carries the old
// stamp (D-060). The reset runs right after the read.
func TestLoginRacingAResetKeepsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user(t, "ana@example.org", pw, store.RoleLecturer)
	e.a.afterUserRead = func() {
		e.a.afterUserRead = nil
		e.reset(t, "ana@example.org", newPw)
	}
	resp := e.do(t, login("ana@example.org", pw))
	if resp.code != http.StatusSeeOther {
		t.Fatalf("the login with the password it read = %d, want 303; the test proves nothing", resp.code)
	}
	if r := e.do(t, req{method: http.MethodGet, path: "/host", cookie: sessionToken(resp)}); r.code != http.StatusSeeOther {
		t.Errorf("the racing login's session = %d, want 303 to /login", r.code)
	}
}
