package auth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bjaksic84/glas/internal/httpx"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/web"
)

// CookieName is the session cookie (spec section 7). The __Host- prefix
// makes browsers require Secure and Path=/, and refuse a Domain.
const CookieName = "__Host-glas_session"

// PlainCookieName is the session cookie on a loopback http:// public URL,
// where Safari drops Secure cookies (Q12, D-058): make run only.
const PlainCookieName = "glas_session"

// PlainCookies reports whether u is a loopback http:// URL, the only case
// that gets cookies without Secure and the __Host- prefix. Any https URL,
// and any other host, keeps them (D-058).
func PlainCookies(u *url.URL) bool {
	if u == nil || u.Scheme != "http" {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.IsLoopback()
}

// Login limits (spec section 7, D-051).
var (
	LoginEmailLimit = kv.Limit{Scope: "login_email", Max: 5, Window: 15 * time.Minute} // failures
	LoginIPLimit    = kv.Limit{Scope: "login_ip", Max: 50, Window: 15 * time.Minute}   // attempts
)

// verifyTimeout bounds a login's password check.
const verifyTimeout = 10 * time.Second

// Messages. One for every failed login, as OWASP's Authentication Cheat Sheet
// advises: it never says whether the email exists.
const (
	msgFailed      = "That email and password don't match an account"
	msgLimited     = "Too many attempts. Try again in a few minutes."
	msgUnavailable = "Sign-in is unavailable right now. Try again in a minute."
)

// Options configure the handlers. glas serve fills them.
type Options struct {
	DB             *store.DB
	Sessions       *Sessions
	Limiter        *kv.Limiter
	Hasher         *Hasher
	Pages          *web.Pages
	TrustedProxies []netip.Prefix
	Metrics        *metrics.Metrics
	Logger         *slog.Logger
	// PlainCookies drops Secure and the __Host- prefix; set it only when
	// PlainCookies(GLAS_PUBLIC_URL) says so.
	PlainCookies bool
}

// Auth holds the login and logout handlers and the session middleware.
type Auth struct {
	o           Options
	sessionName string
	// afterUserRead, when set, runs right after a login reads the user.
	// Tests use it to land a password reset in the middle of a login.
	afterUserRead func()
}

// New checks the options and starts every rate-limit scope's counter at 0.
func New(o Options) (*Auth, error) {
	if o.DB == nil || o.Sessions == nil || o.Limiter == nil || o.Hasher == nil || o.Pages == nil || o.Metrics == nil || o.Logger == nil {
		return nil, errors.New("auth: every option except TrustedProxies is required")
	}
	for _, l := range []kv.Limit{LoginEmailLimit, LoginIPLimit} {
		o.Metrics.RateLimitRejections.WithLabelValues(l.Scope).Add(0)
	}
	a := &Auth{o: o, sessionName: CookieName}
	if o.PlainCookies {
		a.sessionName = PlainCookieName
	}
	return a, nil
}

type userKey struct{}

// UserFrom returns the signed-in user that RequireUser put in ctx.
func UserFrom(ctx context.Context) (store.User, bool) {
	u, ok := ctx.Value(userKey{}).(store.User)
	return u, ok
}

// RequireUser lets a request through only with a live session, and puts its
// user in the request's context. The user is read from Postgres on every
// request, so a password reset or a role change takes effect at once
// (D-049). Without a session, a page request is redirected to /login and a
// JSON request gets 401.
func (a *Auth) RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, err := a.signedIn(r)
		switch {
		case errors.Is(err, ErrNoSession):
			a.clearCookie(w)
			signedOut(w, r)
			return
		case err != nil:
			a.o.Logger.ErrorContext(r.Context(), "session lookup failed", "request_id", httpx.RequestID(r.Context()), "error", err.Error())
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	})
}

// signedIn returns the session's user, or ErrNoSession. A session whose user
// is gone, or that a password reset revoked, is deleted (D-060).
func (a *Auth) signedIn(r *http.Request) (store.User, error) {
	c, err := r.Cookie(a.sessionName)
	if err != nil {
		return store.User{}, ErrNoSession
	}
	sess, err := a.o.Sessions.Lookup(r.Context(), c.Value)
	if err != nil {
		return store.User{}, err
	}
	u, err := a.o.DB.UserByID(r.Context(), sess.UserID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !sess.ValidFor(u)) {
		if err := a.o.Sessions.Delete(r.Context(), c.Value); err != nil {
			return store.User{}, err
		}
		return store.User{}, ErrNoSession
	}
	return u, err
}

func signedOut(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "signed_out", "message": "Sign in first."}})
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// LoginPage is GET /login. Someone signed in already goes on to /host.
func (a *Auth) LoginPage() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if _, err := a.signedIn(r); err == nil {
			http.Redirect(w, r, "/host", http.StatusSeeOther)
			return
		}
		a.o.Pages.Render(w, r, http.StatusOK, "login", nil, web.LoginPage{})
	})
}

// ViewUser is what the layout shows of u.
func ViewUser(u store.User) *web.User {
	return &web.User{Name: u.DisplayName}
}

// Login is POST /login (spec section 7):
//  1. The attempt counts against the client's IP (50 in 15 minutes) and the
//     email (5 in 15 minutes; a success resets it, so it counts failures),
//     before any password is checked. Counting first, with INCR, keeps
//     concurrent attempts from slipping past (D-051).
//  2. The password is verified with argon2id; an unknown email costs one
//     too, so the answer's timing doesn't tell whether an account exists.
//  3. A failure is audited and answered with the one message.
//  4. A success starts a session, is audited, and redirects to /host. If the
//     audit fails, so does the login.
func (a *Auth) Login() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if err := r.ParseForm(); err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
		email := strings.TrimSpace(r.PostForm.Get("email"))
		password := r.PostForm.Get("password")
		emailKey := strings.ToLower(email)
		page := web.LoginPage{Email: email}

		ip := httpx.ClientIP(r, a.o.TrustedProxies)
		if !a.allow(w, r, LoginIPLimit, httpx.IPKey(ip), page) || !a.allow(w, r, LoginEmailLimit, emailKey, page) {
			return
		}
		u, reason, err := a.verify(r.Context(), email, password)
		switch {
		case err != nil:
			a.unavailable(w, r, page, err)
		case reason != "":
			a.fail(w, r, u, reason, page)
		default:
			a.succeed(w, r, emailKey, u)
		}
	})
}

// allow counts this attempt against one limit and refuses it when it's over.
func (a *Auth) allow(w http.ResponseWriter, r *http.Request, lim kv.Limit, key string, page web.LoginPage) bool {
	n, retry, err := a.o.Limiter.Hit(r.Context(), lim, key)
	if err != nil {
		a.unavailable(w, r, page, err)
		return false
	}
	if n <= lim.Max {
		return true
	}
	a.o.Metrics.RateLimitRejections.WithLabelValues(lim.Scope).Inc()
	w.Header().Set("Retry-After", strconv.Itoa(int(retry/time.Second)))
	page.Error = msgLimited
	a.o.Pages.Render(w, r, http.StatusTooManyRequests, "login", nil, page)
	return false
}

// verify returns the user and "" when the password is right, or the reason
// it failed. Every path runs one argon2id.
func (a *Auth) verify(ctx context.Context, email, password string) (u store.User, reason string, err error) {
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	if email == "" {
		return store.User{}, "unknown_email", a.o.Hasher.VerifyDummy(password)
	}
	u, err = a.o.DB.UserByEmail(ctx, email)
	if errors.Is(err, store.ErrNotFound) {
		return store.User{}, "unknown_email", a.o.Hasher.VerifyDummy(password)
	}
	if err != nil {
		return store.User{}, "", err
	}
	if a.afterUserRead != nil {
		a.afterUserRead()
	}
	if utf8.RuneCountInString(password) > MaxPasswordLen {
		// No stored password is this long; one dummy hash keeps the cost.
		return u, "wrong_password", a.o.Hasher.VerifyDummy("")
	}
	ok, err := a.o.Hasher.Verify(password, u.PasswordHash)
	switch {
	case errors.Is(err, ErrMalformedHash):
		a.o.Logger.ErrorContext(ctx, "stored password hash is malformed", "user_id", u.ID)
		return u, "wrong_password", nil
	case err != nil:
		return store.User{}, "", err
	case !ok:
		return u, "wrong_password", nil
	}
	return u, "", nil
}

func (a *Auth) fail(w http.ResponseWriter, r *http.Request, u store.User, reason string, page web.LoginPage) {
	ctx := r.Context()
	e := store.AuditEvent{Action: "login.failure", Meta: map[string]string{"reason": reason}}
	if u.ID != "" {
		e.Target = "user:" + u.ID
	}
	if err := a.o.DB.Audit(ctx, e); err != nil {
		a.o.Logger.ErrorContext(ctx, "audit login.failure failed", "request_id", httpx.RequestID(ctx), "error", err.Error())
	}
	page.Error = msgFailed
	a.o.Pages.Render(w, r, http.StatusUnauthorized, "login", nil, page)
}

// succeed finishes a login: the email's count resets, any older session of
// this browser ends, and a new one starts.
func (a *Auth) succeed(w http.ResponseWriter, r *http.Request, emailKey string, u store.User) {
	ctx := r.Context()
	page := web.LoginPage{Email: u.Email}
	if err := a.o.Limiter.Reset(ctx, LoginEmailLimit, emailKey); err != nil {
		a.unavailable(w, r, page, err)
		return
	}
	if old, err := r.Cookie(a.sessionName); err == nil {
		if err := a.o.Sessions.Delete(ctx, old.Value); err != nil {
			a.unavailable(w, r, page, err)
			return
		}
	}
	token, err := a.o.Sessions.Create(ctx, u)
	if err != nil {
		a.unavailable(w, r, page, err)
		return
	}
	if err := a.o.DB.Audit(ctx, store.AuditEvent{ActorID: u.ID, Action: "login.success", Target: "user:" + u.ID}); err != nil {
		// A login that isn't audited doesn't sign anyone in (D-052).
		if delErr := a.o.Sessions.Delete(context.WithoutCancel(ctx), token); delErr != nil {
			err = errors.Join(err, delErr)
		}
		a.unavailable(w, r, page, err)
		return
	}
	http.SetCookie(w, a.cookie(a.sessionName, token, 0))
	http.Redirect(w, r, "/host", http.StatusSeeOther)
}

func (a *Auth) unavailable(w http.ResponseWriter, r *http.Request, page web.LoginPage, err error) {
	a.o.Logger.ErrorContext(r.Context(), "sign-in unavailable", "request_id", httpx.RequestID(r.Context()), "error", err.Error())
	page.Error = msgUnavailable
	a.o.Pages.Render(w, r, http.StatusServiceUnavailable, "login", nil, page)
}

// Logout is POST /logout: it ends the session, if any, clears the cookie and
// redirects to /login.
func (a *Auth) Logout() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(a.sessionName); err == nil {
			if err := a.o.Sessions.Delete(r.Context(), c.Value); err != nil {
				a.logoutFailed(w, r, err)
				return
			}
		}
		a.clearCookie(w)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
}

func (a *Auth) logoutFailed(w http.ResponseWriter, r *http.Request, err error) {
	a.o.Logger.ErrorContext(r.Context(), "logout failed", "request_id", httpx.RequestID(r.Context()), "error", err.Error())
	http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
}

// cookie builds a cookie with the attributes every Glas cookie has: Path=/,
// HttpOnly, SameSite=Lax, and Secure unless PlainCookies is set.
func (a *Auth) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // G124: Secure is off only for a loopback http:// public URL, make run (D-058).
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		Secure: !a.o.PlainCookies, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	}
}

func (a *Auth) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, a.cookie(a.sessionName, "", -1))
}
