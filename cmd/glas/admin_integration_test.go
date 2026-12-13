//go:build integration

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/testenv"
	"github.com/bjaksic84/glas/migrations"
)

// migratedDatabase returns the URL of a fresh, migrated test database.
func migratedDatabase(t *testing.T) string {
	t.Helper()
	u := testenv.DatabaseURL(t)
	m, err := store.NewMigrator(config.Secret(u), migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	if _, err := m.Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	return u
}

// Plan S1b, check 6: create-user takes the password from
// GLAS_ADMIN_PASSWORD_FILE or from stdin, stores an argon2id hash with the
// production parameters, audits user.create, and never prints the password.
func TestAdminCreateUser(t *testing.T) {
	t.Parallel()
	dbURL := migratedDatabase(t)
	secrets := []string{password(t, dbURL)}
	db, err := store.Open(t.Context(), config.Secret(dbURL), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const filePassword = "file-password-of-some-length"
	file := filepath.Join(t.TempDir(), "admin_password")
	if err := os.WriteFile(file, []byte(filePassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const stdinPassword = "stdin password, also long enough"

	tests := []struct {
		name, email, role, password string
		env                         map[string]string
		stdin                       string
		args                        []string
		wantName                    string
	}{
		{"from the file", "Admin@Example.org", "admin", filePassword,
			map[string]string{"GLAS_DATABASE_URL": dbURL, "GLAS_ADMIN_PASSWORD_FILE": file}, "", nil, "Admin"},
		{"from stdin", "lect@example.org", "lecturer", stdinPassword,
			map[string]string{"GLAS_DATABASE_URL": dbURL}, stdinPassword + "\r\n", []string{"--name", "Dr. Lecturer"}, "Dr. Lecturer"},
	}
	for _, tt := range tests {
		var stdout, stderr bytes.Buffer
		args := append([]string{"create-user", "--email", tt.email, "--role", tt.role}, tt.args...)
		code := runAdmin(args, strings.NewReader(tt.stdin), &stdout, &stderr, envMap(tt.env))
		out := stdout.String() + stderr.String()
		if code != exitOK {
			t.Fatalf("%s: exit %d: %s", tt.name, code, redact(out, secrets))
		}
		if strings.Contains(out, tt.password) || redact(out, secrets) != out {
			t.Errorf("%s: the output contains a password", tt.name)
		}

		u, err := db.UserByEmail(t.Context(), tt.email)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if u.Role != tt.role || u.DisplayName != tt.wantName {
			t.Errorf("%s: stored user %+v", tt.name, u)
		}
		if !strings.HasPrefix(u.PasswordHash, "$argon2id$v=19$m=19456,t=2,p=1$") {
			t.Errorf("%s: hash %.40q… doesn't use the production parameters", tt.name, u.PasswordHash)
		}
		h, err := auth.NewHasher(auth.DefaultParams)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := h.Verify(tt.password, u.PasswordHash); !ok || err != nil {
			t.Errorf("%s: Verify(stored hash) = %v, %v", tt.name, ok, err)
		}
		if !strings.Contains(stdout.String(), u.ID) {
			t.Errorf("%s: stdout %q doesn't name the new user's ID", tt.name, stdout.String())
		}
	}

	var audits int
	err = db.Pool().QueryRow(t.Context(),
		`SELECT count(*) FROM audit_events WHERE action = 'user.create' AND actor_user_id IS NULL AND meta->>'via' = 'cli'`).Scan(&audits)
	if err != nil || audits != 2 {
		t.Errorf("user.create audit rows from the CLI = %d, %v; want 2", audits, err)
	}

	// The same email again, in another case, is refused plainly.
	var stdout, stderr bytes.Buffer
	code := runAdmin([]string{"create-user", "--email", "admin@example.ORG", "--role", "admin"},
		strings.NewReader(stdinPassword+"\n"), &stdout, &stderr, envMap(map[string]string{"GLAS_DATABASE_URL": dbURL}))
	if code != exitFail || !strings.Contains(stderr.String(), "already exists") {
		t.Errorf("duplicate: exit %d, stderr %q", code, redact(stderr.String(), secrets))
	}
}

var argon2Hash = regexp.MustCompile(`\$argon2id\$[^"\s]*`)

// Plan S1c, checks 2 and 3: reset-password stores a new argon2id hash and a
// new stamp, audits user.password_reset without an actor, and never prints
// the password or the hash, nor writes either into the audit log.
func TestAdminResetPassword(t *testing.T) {
	t.Parallel()
	dbURL := migratedDatabase(t)
	secrets := []string{password(t, dbURL)}
	db, err := store.Open(t.Context(), config.Secret(dbURL), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h, err := auth.NewHasher(auth.DefaultParams)
	if err != nil {
		t.Fatal(err)
	}
	const oldPassword = "the old password, long enough"
	oldHash := h.Hash(oldPassword)
	ana, err := db.CreateUser(t.Context(), store.NewUser{Email: "ana@example.org", PasswordHash: oldHash, Role: store.RoleLecturer, DisplayName: "Ana"},
		store.AuditEvent{Action: "user.create"})
	if err != nil {
		t.Fatal(err)
	}

	const filePassword = "the file's new password"
	file := filepath.Join(t.TempDir(), "admin_password")
	if err := os.WriteFile(file, []byte(filePassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const stdinPassword = "stdin's new password, also long"
	var stamps []time.Time
	for _, tt := range []struct {
		name, password, stdin string
		env                   map[string]string
	}{
		{"from the file", filePassword, "", map[string]string{"GLAS_DATABASE_URL": dbURL, "GLAS_ADMIN_PASSWORD_FILE": file}},
		{"from stdin", stdinPassword, stdinPassword + "\n", map[string]string{"GLAS_DATABASE_URL": dbURL}},
	} {
		var stdout, stderr bytes.Buffer
		code := runAdmin([]string{"reset-password", "--email", "ANA@example.org"}, strings.NewReader(tt.stdin), &stdout, &stderr, envMap(tt.env))
		out := stdout.String() + stderr.String()
		if code != exitOK {
			t.Fatalf("%s: exit %d: %s", tt.name, code, redact(out, secrets))
		}
		u, err := db.UserByID(t.Context(), ana.ID)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, tt.password) || strings.Contains(out, u.PasswordHash) || redact(out, secrets) != out {
			t.Errorf("%s: the output contains a password or the hash", tt.name)
		}
		if !strings.Contains(stdout.String(), ana.ID) || strings.Contains(out, "ana@example.org") {
			t.Errorf("%s: stdout %q should name the user's ID, never the email", tt.name, stdout.String())
		}
		okNew, err1 := h.Verify(tt.password, u.PasswordHash)
		okOld, err2 := h.Verify(oldPassword, u.PasswordHash)
		if !okNew || okOld || err1 != nil || err2 != nil {
			t.Errorf("%s: the new password verifies: %v; the old one: %v (%v, %v)", tt.name, okNew, okOld, err1, err2)
		}
		if u.SessionsValidAfter == nil || (len(stamps) > 0 && !u.SessionsValidAfter.After(stamps[len(stamps)-1])) {
			t.Errorf("%s: stamp %v doesn't move forward from %v", tt.name, u.SessionsValidAfter, stamps)
		} else {
			stamps = append(stamps, *u.SessionsValidAfter)
		}
	}

	rows, err := db.Pool().Query(t.Context(), `SELECT action, coalesce(actor_user_id::text, ''), coalesce(target, ''), meta::text
		FROM audit_events WHERE action = 'user.password_reset' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var resets []string
	for rows.Next() {
		var action, actor, target, meta string
		if err := rows.Scan(&action, &actor, &target, &meta); err != nil {
			t.Fatal(err)
		}
		resets = append(resets, action+" actor="+actor+" target="+target+" meta="+meta)
	}
	rows.Close()
	want := "user.password_reset actor= target=user:" + ana.ID + ` meta={"via": "cli"}`
	if len(resets) != 2 || resets[0] != want || resets[1] != want {
		// Never print a hash, even of a test password.
		t.Errorf("user.password_reset rows = %q, want twice %q", argon2Hash.ReplaceAllString(strings.Join(resets, "\n"), "[hash]"), want)
	}
	var everything string
	if err := db.Pool().QueryRow(t.Context(), `SELECT string_agg(action || coalesce(target, '') || meta::text, ' ') FROM audit_events`).Scan(&everything); err != nil {
		t.Fatal(err)
	}
	final, _ := db.UserByID(t.Context(), ana.ID)
	for _, secret := range []string{filePassword, stdinPassword, oldHash, final.PasswordHash, "$argon2id$"} {
		if strings.Contains(everything, secret) {
			t.Errorf("the audit log holds a password or a hash")
		}
	}

	var stdout, stderr bytes.Buffer
	code := runAdmin([]string{"reset-password", "--email", "nobody@example.org"}, strings.NewReader(stdinPassword+"\n"),
		&stdout, &stderr, envMap(map[string]string{"GLAS_DATABASE_URL": dbURL}))
	if out := stdout.String() + stderr.String(); code != exitFail || !strings.Contains(out, "no user has that email") || strings.Contains(out, "nobody") {
		t.Errorf("unknown email: exit %d, output %q; want exit 1, the message, and not the email", code, redact(out, secrets))
	}
}
