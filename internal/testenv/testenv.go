// Package testenv connects integration tests to the Postgres and Valkey that
// scripts/dev-deps.sh starts for make test-integration (D-036). Tests that
// use it carry the integration build tag (D-037).
//
// Each test gets its own state (D-038): a fresh database owned by a role
// without superuser rights, the privileges glas has on the VM and in
// Kubernetes, and a Valkey key prefix no other test uses. A missing variable
// fails the test rather than skipping it, so a broken setup can't pass.
//
// Nothing here prints a URL: they carry passwords.
package testenv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// The variables dev-deps.sh sets.
const (
	envDatabaseURL     = "GLAS_TEST_DATABASE_URL" // a superuser, for creating databases
	envRedisURL        = "GLAS_TEST_REDIS_URL"
	envPostgresVersion = "GLAS_TEST_POSTGRES_VERSION"
	envValkeyVersion   = "GLAS_TEST_VALKEY_VERSION"
)

// appRole owns every test database. It has no superuser, CREATEDB or
// CREATEROLE rights, like the glas role in production (spec section 7).
const appRole = "glas_app"

const timeout = 30 * time.Second

func required(t testing.TB, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set: run integration tests with make test-integration", name)
	}
	return v
}

// PostgresVersion is the Postgres major version of this run, such as "16".
func PostgresVersion(t testing.TB) string { return required(t, envPostgresVersion) }

// ValkeyVersion is the Valkey version of this run, such as "7.2" or "8".
func ValkeyVersion(t testing.TB) string { return required(t, envValkeyVersion) }

// AdminDatabaseURL is the superuser URL. Tests use it only to inspect the
// server; the app under test gets DatabaseURL.
func AdminDatabaseURL(t testing.TB) string { return required(t, envDatabaseURL) }

// DatabaseURL creates an empty database owned by appRole and returns a URL
// that connects to it as appRole. The database is dropped when the test ends.
func DatabaseURL(t testing.TB) string {
	t.Helper()
	admin := AdminDatabaseURL(t)
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("%s is not a valid URL", envDatabaseURL) // url.Parse quotes its input, password included
	}
	password, _ := u.User.Password()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect as the test superuser: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	if err := ensureAppRole(ctx, conn, password); err != nil {
		t.Fatalf("create the %s role: %v", appRole, err)
	}
	name := "glas_test_" + randomHex(t)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+" OWNER "+appRole); err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}
	t.Cleanup(func() { dropDatabase(t, admin, name) })

	u.User = url.UserPassword(appRole, password)
	u.Path = "/" + name
	return u.String()
}

// ensureAppRole creates appRole once per Postgres container. Test packages run
// in parallel processes, so a transaction-scoped advisory lock serialises
// them. The role shares the superuser's password: both are throwaway, and a
// fixed password means no process can change it under another.
func ensureAppRole(ctx context.Context, conn *pgx.Conn, password string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('glas-testenv-role'))"); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", appRole).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		// CREATE ROLE takes no parameters, so format() quotes the password.
		var stmt string
		err := tx.QueryRow(ctx,
			"SELECT format('CREATE ROLE %I LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE', $1::text, $2::text)",
			appRole, password).Scan(&stmt)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func dropDatabase(t testing.TB, admin, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Errorf("drop database %s: connect: %v", name, err)
		return
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
		t.Errorf("drop database %s: %v", name, err)
	}
}

// RedisURL is the Valkey URL of this run.
func RedisURL(t testing.TB) string { return required(t, envRedisURL) }

// RedisPrefix returns a key prefix that no other test uses. Keys under it are
// deleted when the test ends.
func RedisPrefix(t testing.TB) string {
	t.Helper()
	raw := RedisURL(t)
	prefix := "glas-test-" + randomHex(t) + ":"
	t.Cleanup(func() {
		opts, err := redis.ParseURL(raw)
		if err != nil {
			t.Errorf("%s is not a valid Redis URL", envRedisURL)
			return
		}
		rdb := redis.NewClient(opts)
		defer func() { _ = rdb.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		iter := rdb.Scan(ctx, 0, prefix+"*", 100).Iterator()
		for iter.Next(ctx) {
			if err := rdb.Unlink(ctx, iter.Val()).Err(); err != nil {
				t.Errorf("delete test keys: %v", err)
				return
			}
		}
		if err := iter.Err(); err != nil {
			t.Errorf("scan test keys: %v", err)
		}
	})
	return prefix
}

func randomHex(t testing.TB) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
