// Package kv is Glas's Valkey client. Valkey holds only what can be rebuilt:
// event streams, live counts, lecturer sessions and rate limits (spec
// section 3).
//
// Every key goes through Key, which adds GLAS_REDIS_PREFIX. Code that uses
// the client sticks to commands Valkey 7.2 has, the version Ubuntu 24.04
// ships for the VM; CI runs the integration tests against 7.2 and 8.
package kv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/bjaksic84/glas/internal/config"
)

// Client is the Valkey client of one process.
type Client struct {
	rdb    *redis.Client
	prefix string
}

// Open builds a client from GLAS_REDIS_URL. It doesn't connect: connections
// open on first use, and /readyz reports Valkey until it answers.
func Open(url config.Secret, prefix string) (*Client, error) {
	opts, err := redis.ParseURL(url.Reveal())
	if err != nil {
		// ParseURL's errors can quote the URL, password included.
		return nil, errors.New("GLAS_REDIS_URL is not a valid Redis URL")
	}
	// The default "auto" mode sends CLIENT MAINT_NOTIFICATIONS ON, which
	// Valkey 7.2 doesn't have (D-041).
	opts.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	// Without this, go-redis swaps the caller's context for
	// context.Background() on every read and write, and only its 5 s
	// ReadTimeout ends a stalled call. Every call must end at its context's
	// deadline: readiness's 500 ms, a request's, the drain's (D-045).
	opts.ContextTimeoutEnabled = true
	return &Client{rdb: redis.NewClient(opts), prefix: prefix}, nil
}

// Key joins parts with ":" after the prefix: Key("auth", h) is "glas:auth:h"
// with the default prefix. Every key Glas uses is built here.
func (c *Client) Key(parts ...string) string {
	return c.prefix + strings.Join(parts, ":")
}

// Redis is the go-redis client, for commands. Build keys with Key.
func (c *Client) Redis() *redis.Client { return c.rdb }

// Close closes every connection. Call it after the HTTP server has drained.
func (c *Client) Close() error { return c.rdb.Close() }

// Ping is the readiness check. Its error is fixed text, safe for /readyz
// (D-040).
func (c *Client) Ping(ctx context.Context) error {
	if err := c.rdb.Ping(ctx).Err(); err != nil {
		return pingError(ctx, err)
	}
	return nil
}

func pingError(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		return errors.New("no answer in time")
	case redis.IsAuthError(err):
		return errors.New("authentication failed")
	default:
		return errors.New("connection failed")
	}
}

// SetLogger sends go-redis's own messages, which it otherwise prints to
// stderr, to log at warn level. go-redis has one logger per process, so
// glas serve calls this once at start.
func SetLogger(log *slog.Logger) {
	redis.SetLogger(logger{log})
}

type logger struct{ log *slog.Logger }

func (l logger) Printf(ctx context.Context, format string, v ...any) {
	l.log.WarnContext(ctx, fmt.Sprintf(format, v...), "source", "go-redis")
}
