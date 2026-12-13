//go:build integration

package store_test

import (
	"context"
	"errors"
	"io/fs"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/testenv"
	"github.com/bjaksic84/glas/migrations"
)

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	return c
}

func open(t *testing.T, u string) *store.DB {
	t.Helper()
	db, err := store.Open(ctx(t), config.Secret(u), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func migrate(t *testing.T, u string) []store.Migration {
	t.Helper()
	m, err := store.NewMigrator(config.Secret(u), migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	applied, err := m.Up(ctx(t))
	if err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	return applied
}

// Plan S1a, check 1: up creates the tables, a second up changes nothing, and
// status lists every migration as applied. Check 3: as a non-superuser.
func TestMigrateUpThenStatus(t *testing.T) {
	t.Parallel()
	u := testenv.DatabaseURL(t)
	want, err := fs.Glob(migrations.FS, "*.sql") // every embedded migration, in order
	if err != nil || len(want) == 0 {
		t.Fatalf("embedded migrations: %v, %v", want, err)
	}
	first := migrate(t, u)
	if len(first) != len(want) {
		t.Fatalf("first up applied %d migrations, want %d: %+v", len(first), len(want), first)
	}
	if again := migrate(t, u); len(again) != 0 {
		t.Errorf("second up applied %+v, want nothing", again)
	}

	m, err := store.NewMigrator(config.Secret(u), migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	status, err := m.Status(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(status) != len(want) {
		t.Fatalf("status lists %d migrations, want %d", len(status), len(want))
	}
	for i, s := range status {
		if s.Name != want[i] || !s.Applied || s.AppliedAt.IsZero() {
			t.Errorf("status[%d] = %+v, want %s applied", i, s, want[i])
		}
	}

	var tables int
	err = open(t, u).Pool().QueryRow(ctx(t), `SELECT count(*) FROM pg_tables
		WHERE schemaname = 'public' AND tablename IN ('users', 'rooms', 'audit_events')`).Scan(&tables)
	if err != nil || tables != 3 {
		t.Errorf("found %d of the 3 tables (err %v)", tables, err)
	}
}

// Plan S1a, check 2 (spec section 5: "concurrent runs are safe"): two
// migrators start at once, with a slow migration so they overlap. Both
// succeed, and each migration is applied exactly once.
func TestConcurrentMigrationsApplyOnce(t *testing.T) {
	t.Parallel()
	u := testenv.DatabaseURL(t)
	fsys := fstest.MapFS{"00004_slow.sql": {Data: []byte("-- +goose Up\nSELECT pg_sleep(2);\n")}}
	for _, name := range []string{"00001_users.sql", "00002_rooms.sql", "00003_audit_events.sql"} {
		b, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fsys[name] = &fstest.MapFile{Data: b}
	}

	var wg sync.WaitGroup
	results := make([][]store.Migration, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			m, err := store.NewMigrator(config.Secret(u), fsys)
			if err != nil {
				errs[i] = err
				return
			}
			defer func() { _ = m.Close() }()
			<-start
			results[i], errs[i] = m.Up(ctx(t))
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("migrator %d: %v", i, err)
		}
	}
	if total := len(results[0]) + len(results[1]); total != 4 {
		t.Errorf("the two runs applied %d and %d migrations, want 4 in all", len(results[0]), len(results[1]))
	}

	var dupes int
	err := open(t, u).Pool().QueryRow(ctx(t), `SELECT count(*) FROM (
		SELECT version_id FROM goose_db_version WHERE is_applied GROUP BY version_id HAVING count(*) > 1) d`).Scan(&dupes)
	if err != nil || dupes != 0 {
		t.Errorf("%d migrations recorded more than once (err %v)", dupes, err)
	}
}

// Plan S1a, check 4: the rules spec sections 2 and 5 put on the schema.
func TestSchemaRules(t *testing.T) {
	t.Parallel()
	u := testenv.DatabaseURL(t)
	migrate(t, u)
	pool := open(t, u).Pool()

	exec := func(sql string, args ...any) error {
		_, err := pool.Exec(ctx(t), sql, args...)
		return err
	}
	code := func(err error) string {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			return pgErr.Code
		}
		if err != nil {
			return err.Error()
		}
		return "ok"
	}
	const (
		ok        = "ok"
		unique    = "23505"
		violation = "23514"
	)
	addUser := "INSERT INTO users (email, password_hash, role, display_name) VALUES ($1, 'x', $2, $3)"
	var owner string
	if err := pool.QueryRow(ctx(t), addUser+" RETURNING id", "Ana@Example.org", "lecturer", "Ana").Scan(&owner); err != nil {
		t.Fatal(err)
	}
	addRoom := "INSERT INTO rooms (owner_id, title, code, status) VALUES ($1, $2, $3, $4)"

	tests := []struct {
		name string
		err  error
		want string
	}{
		{"email unique regardless of case", exec(addUser, "ana@EXAMPLE.org", "lecturer", "Ana 2"), unique},
		{"role admin", exec(addUser, "root@example.org", "admin", "Root"), ok},
		{"role outside the list", exec(addUser, "t@example.org", "teacher", "T"), violation},
		{"empty display name", exec(addUser, "e@example.org", "lecturer", ""), violation},
		{"title of 120 characters", exec(addRoom, owner, strings.Repeat("t", 120), "ABCDEF", "open"), ok},
		{"title of 121 characters", exec(addRoom, owner, strings.Repeat("t", 121), "ABCDEG", "open"), violation},
		{"empty title", exec(addRoom, owner, "", "ABCDEH", "open"), violation},
		{"code with look-alikes 0, O, 1, I, L", exec(addRoom, owner, "t", "AB01IL", "open"), violation},
		{"code with an O", exec(addRoom, owner, "t", "ABCDEO", "open"), violation},
		{"lower-case code", exec(addRoom, owner, "t", "abcdef", "open"), violation},
		{"code of 5 characters", exec(addRoom, owner, "t", "ABCDE", "open"), violation},
		{"status outside the list", exec(addRoom, owner, "t", "ABCDEJ", "deleted"), violation},
		{"code taken by an open room", exec(addRoom, owner, "t", "ABCDEF", "open"), unique},
		{"code taken by a closed room", exec(addRoom, owner, "t", "ABCDEF", "closed"), unique},
		{"archive the room with the code", exec("UPDATE rooms SET status = 'archived' WHERE code = 'ABCDEF'"), ok},
		{"code reused once archived", exec(addRoom, owner, "t", "ABCDEF", "open"), ok},
		{"two archived rooms share a code", exec(addRoom, owner, "t", "XYZ234", "archived"), ok},
		{"audit action in the list", exec("INSERT INTO audit_events (actor_user_id, action) VALUES ($1, 'login.success')", owner), ok},
		{"audit action outside the list", exec("INSERT INTO audit_events (action) VALUES ('login.maybe')"), violation},
		{"audit action user.password_reset", exec("INSERT INTO audit_events (action) VALUES ('user.password_reset')"), ok},
		{"audit action user.enable", exec("INSERT INTO audit_events (action) VALUES ('user.enable')"), ok},
	}
	for _, tt := range tests {
		if got := code(tt.err); got != tt.want {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}
}

// Plan S1a, check 5, at the store level: Ping answers with fixed text, and
// never with the password.
func TestPing(t *testing.T) {
	t.Parallel()
	u := testenv.DatabaseURL(t)
	if err := open(t, u).Ping(ctx(t)); err != nil {
		t.Fatalf("Ping against a running Postgres: %v", err)
	}

	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatal("test database URL doesn't parse")
	}
	password, _ := parsed.User.Password()
	const wrong = "wrong-Pa55word-xyz"
	badPassword := *parsed
	badPassword.User = url.UserPassword(parsed.User.Username(), wrong)
	noDatabase := *parsed
	noDatabase.Path = "/glas_no_such_database"
	closedPort := *parsed
	closedPort.Host = "127.0.0.1:1"

	tests := []struct {
		name string
		url  url.URL
		want string
	}{
		{"wrong password", badPassword, "authentication failed"},
		{"no such database", noDatabase, "database does not exist"},
		{"closed port", closedPort, "connection failed"},
	}
	for _, tt := range tests {
		pctx, cancel := context.WithTimeout(ctx(t), 5*time.Second)
		err := open(t, tt.url.String()).Ping(pctx)
		cancel()
		// The password check comes first, so a leak is never printed.
		switch {
		case err == nil:
			t.Errorf("%s: Ping() = nil, want %q", tt.name, tt.want)
		case strings.Contains(err.Error(), password) || strings.Contains(err.Error(), wrong):
			t.Errorf("%s: Ping() error contains a password", tt.name)
		case err.Error() != tt.want:
			t.Errorf("%s: Ping() = %q, want %q", tt.name, err, tt.want)
		}
	}
}

// Readiness asks whether Postgres answers, not whether the pool has a free
// connection: under a burst that holds every connection, a busy but healthy
// replica must stay in rotation, or every replica leaves at once (D-046).
func TestPingWhileThePoolIsBusy(t *testing.T) {
	t.Parallel()
	db, err := store.Open(ctx(t), config.Secret(testenv.DatabaseURL(t)), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	held, err := db.Pool().Acquire(ctx(t)) // the pool's only connection
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	pctx, cancel := context.WithTimeout(ctx(t), 500*time.Millisecond)
	defer cancel()
	if err := db.Ping(pctx); err != nil {
		t.Errorf("Ping with every pool connection busy = %v, want nil", err)
	}
}

// D-152: 00008 drops what the simplification removed, on a database with
// rows.
func TestSimplifyMigrationDropsTheColumns(t *testing.T) {
	t.Parallel()
	u := testenv.DatabaseURL(t)
	migrate(t, u)
	db := open(t, u)
	ana := addUser(t, db, "ana@example.org", store.RoleLecturer)
	addParticipant(t, db, addRoom(t, db, ana, "Physics", "ABCDEF").ID)
	var n int
	if err := db.Pool().QueryRow(ctx(t), `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public'
		AND (table_name, column_name) IN (('rooms', 'qa_enabled'), ('rooms', 'qa_moderation'), ('rooms', 'names_allowed'),
			('rooms', 'last_activity_at'), ('participants', 'display_name'), ('users', 'disabled_at'),
			('questions', 'id'), ('question_votes', 'question_id'))`).Scan(&n); err != nil || n != 0 {
		t.Errorf("after 00008, %d of the dropped columns and tables remain (%v)", n, err)
	}
}
