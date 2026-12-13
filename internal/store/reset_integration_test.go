//go:build integration

package store_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/store"
)

func addUser(t *testing.T, db *store.DB, email, role string) store.User {
	t.Helper()
	u, err := db.CreateUser(ctx(t), store.NewUser{Email: email, PasswordHash: "hash of " + email, Role: role, DisplayName: strings.Split(email, "@")[0]},
		store.AuditEvent{Action: "user.create"})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// Plan S1c, check 1: the new column starts NULL.
func TestSessionsValidAfterStartsNull(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	u := addUser(t, db, "ana@example.org", store.RoleLecturer)
	if u.SessionsValidAfter != nil {
		t.Errorf("SessionsValidAfter = %v for a new user, want nil", u.SessionsValidAfter)
	}
}

// Plan S1c, checks 3 and 8: a reset replaces the hash, moves the stamp
// forward every time, and is audited in the same transaction.
func TestResetPassword(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	u := addUser(t, db, "ana@example.org", store.RoleLecturer)
	reset := func(hash string) store.User {
		t.Helper()
		got, err := db.ResetPassword(ctx(t), "ANA@example.org", hash, store.AuditEvent{Action: "user.password_reset", Meta: map[string]string{"via": "cli"}})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	first := reset("new hash")
	if first.ID != u.ID || first.PasswordHash != "new hash" || first.SessionsValidAfter == nil {
		t.Fatalf("ResetPassword() = %+v", first)
	}
	second := reset("newer hash")
	if !second.SessionsValidAfter.After(*first.SessionsValidAfter) {
		t.Errorf("second stamp %v isn't after the first, %v", second.SessionsValidAfter, first.SessionsValidAfter)
	}
	// A stamp ahead of the clock, as after a failover to a server whose clock
	// is behind, still moves forward.
	future := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := db.Pool().Exec(ctx(t), "UPDATE users SET sessions_valid_after = $2 WHERE id = $1", u.ID, future); err != nil {
		t.Fatal(err)
	}
	if third := reset("newest hash"); !third.SessionsValidAfter.After(future) {
		t.Errorf("stamp %v after a future one, %v; want later", third.SessionsValidAfter, future)
	}

	rows := auditRows(t, db)
	if len(rows) != 4 || rows[1]["action"] != "user.password_reset" || rows[1]["target"] != "user:"+u.ID ||
		rows[1]["actor"] != "" || rows[1]["meta"].(map[string]any)["via"] != "cli" {
		t.Errorf("audit rows = %v", rows)
	}

	if _, err := db.ResetPassword(ctx(t), "nobody@example.org", "x", store.AuditEvent{Action: "user.password_reset"}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("ResetPassword(unknown email) = %v, want ErrNotFound", err)
	}
	if n := len(auditRows(t, db)); n != 4 {
		t.Errorf("%d audit rows after a reset of an unknown email, want 4", n)
	}
}
