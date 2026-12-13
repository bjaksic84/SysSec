package store

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/bjaksic84/glas/internal/config"
)

// Lock probing (D-039). goose's session locker tries pg_try_advisory_lock
// every lockProbeSeconds, up to lockProbes times, so a second glas migrate
// waits up to two minutes for the first to finish, then gives up.
const (
	lockProbeSeconds = 1
	lockProbes       = 120
)

// Migration is one migration file and whether it has been applied.
type Migration struct {
	Version   int64
	Name      string // the file name, such as 00001_users.sql
	Applied   bool
	AppliedAt time.Time     // when it was applied; zero if pending
	Duration  time.Duration // how long Up took to apply it
}

// Migrator applies the migrations in an fs.FS with goose, holding a Postgres
// session-level advisory lock, so concurrent runs are safe (spec section 5).
// It has its own database/sql connection, separate from the app's pool.
//
// Use a Migrator for one Up or Status. The lock's retries count across every
// call on one Migrator (go-retry's WithMaxRetries keeps its counter), so a
// long-lived one would run out of them.
type Migrator struct {
	provider *goose.Provider
}

// NewMigrator prepares the migrations in fsys, normally migrations.FS. It
// doesn't connect until Up or Status.
func NewMigrator(url config.Secret, fsys fs.FS) (*Migrator, error) {
	cc, err := pgx.ParseConfig(url.Reveal())
	if err != nil {
		return nil, errInvalidURL
	}
	if cc.ConnectTimeout == 0 {
		cc.ConnectTimeout = connectTimeout
	}
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(lockProbeSeconds, lockProbes))
	if err != nil {
		return nil, fmt.Errorf("store: migration lock: %w", err)
	}
	db := stdlib.OpenDB(*cc)
	p, err := goose.NewProvider(goose.DialectPostgres, db, fsys, goose.WithSessionLocker(locker))
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: load migrations: %w", err)
	}
	return &Migrator{provider: p}, nil
}

// Up applies every pending migration in order and returns those it applied.
// If another process holds the lock, Up waits for it; by then that process
// has usually applied everything, and Up returns an empty list.
func (m *Migrator) Up(ctx context.Context) ([]Migration, error) {
	results, err := m.provider.Up(ctx)
	if err != nil {
		return nil, fmt.Errorf("migrate up: %w", err)
	}
	applied := make([]Migration, 0, len(results))
	for _, r := range results {
		applied = append(applied, Migration{
			Version:  r.Source.Version,
			Name:     path.Base(r.Source.Path),
			Applied:  true,
			Duration: r.Duration,
		})
	}
	return applied, nil
}

// Status lists every migration, applied or pending, in order.
func (m *Migrator) Status(ctx context.Context) ([]Migration, error) {
	status, err := m.provider.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("migrate status: %w", err)
	}
	out := make([]Migration, 0, len(status))
	for _, s := range status {
		out = append(out, Migration{
			Version:   s.Source.Version,
			Name:      path.Base(s.Source.Path),
			Applied:   s.State == goose.StateApplied,
			AppliedAt: s.AppliedAt,
		})
	}
	return out, nil
}

// Close closes the migrator's connection.
func (m *Migrator) Close() error {
	return m.provider.Close()
}
