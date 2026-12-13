//go:build integration

package testenv_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/bjaksic84/glas/internal/testenv"
)

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func connect(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(ctx(t), url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func redisClient(t *testing.T) *redis.Client {
	t.Helper()
	opts, err := redis.ParseURL(testenv.RedisURL(t))
	if err != nil {
		t.Fatal("GLAS_TEST_REDIS_URL is not a valid Redis URL")
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// The run tests the servers it says it tests: a wrong pin, or a CI matrix leg
// wired to the wrong container, fails here (plan S1a, check 6).
func TestServerVersions(t *testing.T) {
	t.Parallel()
	var pg string
	if err := connect(t, testenv.AdminDatabaseURL(t)).QueryRow(ctx(t), "SHOW server_version").Scan(&pg); err != nil {
		t.Fatal(err)
	}
	if want := testenv.PostgresVersion(t) + "."; !strings.HasPrefix(pg, want) {
		t.Errorf("Postgres server_version = %q, want %s*", pg, want)
	}

	info, err := redisClient(t).Info(ctx(t), "server").Result()
	if err != nil {
		t.Fatal(err)
	}
	valkey := ""
	for _, line := range strings.Split(info, "\r\n") {
		if v, ok := strings.CutPrefix(line, "valkey_version:"); ok {
			valkey = v
		}
	}
	if want := testenv.ValkeyVersion(t) + "."; !strings.HasPrefix(valkey, want) {
		t.Errorf("valkey_version = %q, want %s*", valkey, want)
	}
	t.Logf("Postgres %s, Valkey %s", pg, valkey)
}

// Each test database is empty, separate, and owned by a role without
// superuser rights, as in production (plan S1a, check 3).
func TestDatabaseIsFreshAndUnprivileged(t *testing.T) {
	t.Parallel()
	a, b := testenv.DatabaseURL(t), testenv.DatabaseURL(t)
	if a == b {
		t.Fatal("two calls returned the same database")
	}
	conn := connect(t, a)
	var user string
	var super, createDB, createRole bool
	err := conn.QueryRow(ctx(t),
		"SELECT rolname, rolsuper, rolcreatedb, rolcreaterole FROM pg_roles WHERE rolname = current_user").
		Scan(&user, &super, &createDB, &createRole)
	if err != nil {
		t.Fatal(err)
	}
	if super || createDB || createRole {
		t.Errorf("test role %s: superuser %v, createdb %v, createrole %v; want none", user, super, createDB, createRole)
	}
	var owner string
	if err := conn.QueryRow(ctx(t),
		"SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = current_database()").Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != user {
		t.Errorf("database owner = %s, want the connecting role %s", owner, user)
	}
	var tables int
	if err := conn.QueryRow(ctx(t), "SELECT count(*) FROM pg_tables WHERE schemaname = 'public'").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 0 {
		t.Errorf("a fresh database has %d tables", tables)
	}
}

// A test's database is dropped and its keys deleted when it ends.
func TestCleanup(t *testing.T) {
	t.Parallel()
	var db, prefix string
	t.Run("inner", func(t *testing.T) {
		db = testenv.DatabaseURL(t)
		prefix = testenv.RedisPrefix(t)
		if err := redisClient(t).Set(ctx(t), prefix+"k", "v", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
	})
	name := db[strings.LastIndex(db, "/")+1:]
	if i := strings.IndexByte(name, '?'); i >= 0 {
		name = name[:i]
	}
	var exists bool
	if err := connect(t, testenv.AdminDatabaseURL(t)).QueryRow(ctx(t),
		"SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Errorf("database %s still exists after its test ended", name)
	}
	if n, err := redisClient(t).Exists(ctx(t), prefix+"k").Result(); err != nil || n != 0 {
		t.Errorf("key under the test prefix: exists = %d, err = %v; want deleted", n, err)
	}
}
