//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/testenv"
)

func password(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("test URL doesn't parse")
	}
	p, _ := u.User.Password()
	if p == "" {
		t.Fatal("test URL has no password; the secret checks below would prove nothing")
	}
	return p
}

// Plan S1a, check 5 (spec section 6): /readyz is 200 while Postgres and
// Valkey answer, and 503 naming the one that doesn't, with fixed text and
// never a password, in the body or in the log.
func TestServeReadiness(t *testing.T) {
	t.Parallel()
	dbURL, redisURL := testenv.DatabaseURL(t), testenv.RedisURL(t)
	secrets := []string{password(t, dbURL), password(t, redisURL)}

	t.Run("both answer", func(t *testing.T) {
		t.Parallel()
		c := startServe(t, 0, "GLAS_DATABASE_URL="+dbURL, "GLAS_REDIS_URL="+redisURL)
		code, body := fetch(t, http.MethodGet, c.ops+"/readyz")
		if code != http.StatusOK || !strings.Contains(body, `"status":"ok"`) {
			t.Errorf("/readyz = %d %s, want 200 ok", code, redact(body, secrets))
		}
		stopServe(t, c, secrets)
	})

	t.Run("neither answers", func(t *testing.T) {
		t.Parallel()
		const wrong = "wrong-Pa55word-readyz"
		badRedis, _ := url.Parse(redisURL)
		badRedis.User = url.UserPassword("", wrong)
		closedPG, _ := url.Parse(dbURL)
		closedPG.Host = "127.0.0.1:1"
		c := spawnServe(t, 0, "GLAS_DATABASE_URL="+closedPG.String(), "GLAS_REDIS_URL="+badRedis.String())
		c.waitFor(t, "/livez")

		var got struct {
			Status  string            `json:"status"`
			Failing map[string]string `json:"failing"`
		}
		all := append(secrets, wrong)
		code, body := fetch(t, http.MethodGet, c.ops+"/readyz")
		if redact(body, all) != body {
			t.Errorf("/readyz body contains a password: %s", redact(body, all))
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("/readyz body isn't JSON: %q", redact(body, all))
		}
		want := map[string]string{"postgres": "connection failed", "valkey": "authentication failed"}
		if code != http.StatusServiceUnavailable || got.Failing["postgres"] != want["postgres"] || got.Failing["valkey"] != want["valkey"] {
			t.Errorf("/readyz = %d %s, want 503 with failing %v", code, redact(body, all), want)
		}
		// Liveness never depends on Postgres or Valkey (D-009).
		if code := status(t, c.ops+"/livez"); code != http.StatusOK {
			t.Errorf("/livez = %d while the dependencies are down, want 200", code)
		}
		stopServe(t, c, all)
	})
}

// stopServe sends SIGTERM, waits for a clean exit, and checks that no secret
// reached the log.
func stopServe(t *testing.T, c *child, secrets []string) {
	t.Helper()
	c.sigterm(t)
	stopServeWait(t, c, secrets)
}

// stopServeWait is stopServe after the SIGTERM was sent.
func stopServeWait(t *testing.T, c *child, secrets []string) {
	t.Helper()
	select {
	case err := <-c.exited:
		if err != nil {
			t.Errorf("glas serve exited with %v:\n%s", err, redact(c.out.String(), secrets))
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("glas serve did not exit after SIGTERM:\n%s", redact(c.out.String(), secrets))
	}
	if out := c.out.String(); redact(out, secrets) != out {
		t.Errorf("glas serve's output contains a password:\n%s", redact(out, secrets))
	}
}

// redact replaces every secret in s, so a failure message never repeats a
// password the test found leaking.
func redact(s string, secrets []string) string {
	for _, p := range secrets {
		s = strings.ReplaceAll(s, p, "[redacted]")
	}
	return s
}

// Plan S1b: a real glas serve signs a user in and out, through the whole
// middleware (CrossOriginProtection, body cap, headers).
func TestServeSignIn(t *testing.T) {
	t.Parallel()
	dbURL := migratedDatabase(t)
	secrets := []string{password(t, dbURL), password(t, testenv.RedisURL(t))}
	const pw = "a password long enough to pass"
	db, err := store.Open(t.Context(), config.Secret(dbURL), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h, err := auth.NewHasher(auth.DefaultParams)
	if err != nil {
		t.Fatal(err)
	}
	hash := h.Hash(pw)
	if _, err := db.CreateUser(t.Context(), store.NewUser{Email: "ana@example.org", PasswordHash: hash, Role: "lecturer", DisplayName: "Ana"},
		store.AuditEvent{Action: "user.create"}); err != nil {
		t.Fatal(err)
	}

	for publicURL, cookie := range map[string]string{
		"http://localhost:8080":    auth.PlainCookieName, // make run: plain cookies, so Safari keeps them (D-058)
		"https://glas.example.org": auth.CookieName,      // everywhere else: __Host- and Secure
	} {
		t.Run(publicURL, func(t *testing.T) { serveSignIn(t, dbURL, publicURL, cookie, pw, secrets) })
	}
}

func serveSignIn(t *testing.T, dbURL, publicURL, cookieName, pw string, secrets []string) {
	c := startServe(t, 0, "GLAS_DATABASE_URL="+dbURL, "GLAS_REDIS_URL="+testenv.RedisURL(t),
		"GLAS_REDIS_PREFIX="+testenv.RedisPrefix(t), "GLAS_PUBLIC_URL="+publicURL)
	// No keep-alive: Go's client can park a spare connection that never
	// sends a request, and http.Server.Shutdown waits up to 5 s for one,
	// longer than this test's 3 s GLAS_SHUTDOWN_TIMEOUT.
	client := &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	type result struct {
		code     int
		location string
		cookies  []*http.Cookie
	}
	send := func(method, path, body, cookie string) result {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, c.app+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return result{resp.StatusCode, resp.Header.Get("Location"), resp.Cookies()}
	}

	if r := send(http.MethodGet, "/login", "", ""); r.code != http.StatusOK {
		t.Errorf("GET /login = %d", r.code)
	}
	r := send(http.MethodPost, "/login", url.Values{"email": {"ana@example.org"}, "password": {pw}}.Encode(), "")
	var token string
	for _, ck := range r.cookies {
		if ck.Name == cookieName {
			token = ck.Value
		}
	}
	if r.code != http.StatusSeeOther || r.location != "/host" || token == "" {
		t.Fatalf("POST /login = %d to %q, cookie %v; want 303 to /host with a session", r.code, r.location, token != "")
	}
	if r := send(http.MethodGet, "/host", "", token); r.code != http.StatusOK {
		t.Errorf("GET /host signed in = %d, want 200", r.code)
	}
	if r := send(http.MethodPost, "/logout", "", token); r.code != http.StatusSeeOther {
		t.Errorf("POST /logout = %d, want 303", r.code)
	}
	if r := send(http.MethodGet, "/host", "", token); r.code != http.StatusSeeOther || r.location != "/login" {
		t.Errorf("GET /host after logout = %d to %q, want 303 to /login", r.code, r.location)
	}
	secrets = append(secrets, pw, token)
	client.CloseIdleConnections()
	stopServe(t, c, secrets)
	if strings.Contains(strings.ToLower(c.out.String()), "ana@example.org") {
		t.Error("glas serve logged the email")
	}
}
