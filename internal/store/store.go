// Package store is Glas's Postgres access: the connection pool and the
// schema migrations. Postgres is the source of truth (spec section 3).
//
// Every call takes a context with a deadline. Errors that reach a client or
// /readyz are fixed text: driver errors can carry the user, the database or
// the host, and a URL error can carry the password.
package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bjaksic84/glas/internal/config"
)

// connectTimeout bounds one connection attempt when the URL doesn't set
// connect_timeout. Callers' deadlines are usually shorter.
const connectTimeout = 5 * time.Second

// errInvalidURL replaces pgx's parse error, which quotes the URL.
var errInvalidURL = errors.New("GLAS_DATABASE_URL is not a valid Postgres URL")

// DB is the Postgres connection pool of one process, plus a one-connection
// pool of its own for the readiness probe.
type DB struct {
	pool  *pgxpool.Pool
	probe *pgxpool.Pool
}

// Open builds a pool of at most maxConns connections (GLAS_DB_MAX_CONNS), and
// the probe's pool of one, so a process uses up to maxConns+1 connections. It
// doesn't connect: connections open on first use, so glas serve starts while
// Postgres is still coming up, and /readyz reports it until it answers.
func Open(ctx context.Context, url config.Secret, maxConns int) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url.Reveal())
	if err != nil {
		return nil, errInvalidURL
	}
	cfg.MaxConns = int32(min(max(maxConns, 1), math.MaxInt32))
	if cfg.ConnConfig.ConnectTimeout == 0 {
		cfg.ConnConfig.ConnectTimeout = connectTimeout
	}
	probeCfg := cfg.Copy()
	probeCfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: create pool: %w", err)
	}
	probe, err := pgxpool.NewWithConfig(ctx, probeCfg)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: create probe pool: %w", err)
	}
	return &DB{pool: pool, probe: probe}, nil
}

// Pool is the pgx pool, for queries.
func (db *DB) Pool() *pgxpool.Pool { return db.pool }

// Close closes every connection. Call it after the HTTP server has drained.
func (db *DB) Close() {
	db.pool.Close()
	db.probe.Close()
}

// Ping is the readiness check: an empty statement on the probe's own
// connection. It asks whether Postgres answers, not whether the request pool
// has a free connection, so a burst that holds every request connection
// doesn't take every replica out of rotation at once (D-046). Its error is
// fixed text, safe for /readyz (D-040).
func (db *DB) Ping(ctx context.Context) error {
	if err := db.probe.Ping(ctx); err != nil {
		return pingError(ctx, err)
	}
	return nil
}

// pingError turns a driver error into one of a few fixed messages.
func pingError(ctx context.Context, err error) error {
	var pgErr *pgconn.PgError
	switch {
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err):
		return errors.New("no answer in time")
	case errors.As(err, &pgErr) && (pgErr.Code == "28P01" || pgErr.Code == "28000"):
		// invalid_password, invalid_authorization_specification
		return errors.New("authentication failed")
	case errors.As(err, &pgErr) && pgErr.Code == "3D000": // invalid_catalog_name
		return errors.New("database does not exist")
	default:
		return errors.New("connection failed")
	}
}
