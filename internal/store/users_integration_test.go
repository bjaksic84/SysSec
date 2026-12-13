//go:build integration

package store_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/testenv"
)

func migrated(t *testing.T) *store.DB {
	t.Helper()
	u := testenv.DatabaseURL(t)
	migrate(t, u)
	return open(t, u)
}

func auditRows(t *testing.T, db *store.DB) []map[string]any {
	t.Helper()
	rows, err := db.Pool().Query(ctx(t), `SELECT coalesce(actor_user_id::text, ''), action, coalesce(target, ''), meta
		FROM audit_events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var actor, action, target string
		var meta []byte
		if err := rows.Scan(&actor, &action, &target, &meta); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(meta, &m)
		out = append(out, map[string]any{"actor": actor, "action": action, "target": target, "meta": m})
	}
	return out
}

func TestCreateAndFindUsers(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	u, err := db.CreateUser(ctx(t), store.NewUser{
		Email: "Ana@Example.org", PasswordHash: "$argon2id$x", Role: store.RoleLecturer, DisplayName: "Ana",
	}, store.AuditEvent{Action: "user.create", Meta: map[string]string{"via": "cli"}})
	if err != nil {
		t.Fatal(err)
	}
	if u.ID == "" || u.Email != "Ana@Example.org" || u.Role != store.RoleLecturer {
		t.Errorf("CreateUser() = %+v", u)
	}

	// Email lookups ignore case, as citext does.
	byEmail, err := db.UserByEmail(ctx(t), "ana@EXAMPLE.ORG")
	if err != nil || byEmail.ID != u.ID || byEmail.PasswordHash != "$argon2id$x" {
		t.Errorf("UserByEmail() = %+v, %v", byEmail, err)
	}
	byID, err := db.UserByID(ctx(t), u.ID)
	if err != nil || byID.Email != u.Email {
		t.Errorf("UserByID() = %+v, %v", byID, err)
	}

	// The audit event was written with the user, in one transaction.
	rows := auditRows(t, db)
	if len(rows) != 1 || rows[0]["action"] != "user.create" || rows[0]["target"] != "user:"+u.ID ||
		rows[0]["actor"] != "" || rows[0]["meta"].(map[string]any)["via"] != "cli" {
		t.Errorf("audit rows = %v", rows)
	}

	// A second account with the same email in another case is a duplicate,
	// and its audit event is rolled back with it.
	_, err = db.CreateUser(ctx(t), store.NewUser{
		Email: "ANA@example.org", PasswordHash: "x", Role: store.RoleAdmin, DisplayName: "Ana 2",
	}, store.AuditEvent{Action: "user.create"})
	if !errors.Is(err, store.ErrDuplicate) {
		t.Errorf("duplicate CreateUser() = %v, want ErrDuplicate", err)
	}
	if n := len(auditRows(t, db)); n != 1 {
		t.Errorf("%d audit rows after a failed create, want 1", n)
	}
}

func TestUnknownUsersAreNotFound(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	for name, err := range map[string]error{
		"unknown email": func() error { _, err := db.UserByEmail(ctx(t), "nobody@example.org"); return err }(),
		"unknown id":    func() error { _, err := db.UserByID(ctx(t), "00000000-0000-4000-8000-000000000000"); return err }(),
		"malformed id":  func() error { _, err := db.UserByID(ctx(t), "not-a-uuid"); return err }(),
		"empty id":      func() error { _, err := db.UserByID(ctx(t), ""); return err }(),
	} {
		if !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", name, err)
		}
	}
}

// Audit rows hold what they're given: an actor or none, a target or none, and
// meta as JSON. Never secrets (spec section 5); the callers' tests check that.
func TestAudit(t *testing.T) {
	t.Parallel()
	db := migrated(t)
	u, err := db.CreateUser(ctx(t), store.NewUser{
		Email: "cy@example.org", PasswordHash: "x", Role: store.RoleLecturer, DisplayName: "Cy",
	}, store.AuditEvent{Action: "user.create"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Audit(ctx(t), store.AuditEvent{ActorID: u.ID, Action: "login.success"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Audit(ctx(t), store.AuditEvent{Action: "login.failure", Meta: map[string]string{"reason": "unknown_email"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.Audit(ctx(t), store.AuditEvent{Action: "login.maybe"}); err == nil {
		t.Error("an action outside the list was stored; want the CHECK to refuse it")
	}
	rows := auditRows(t, db)
	if len(rows) != 3 || rows[1]["actor"] != u.ID || rows[2]["actor"] != "" || rows[2]["meta"].(map[string]any)["reason"] != "unknown_email" {
		t.Errorf("audit rows = %v", rows)
	}
}
