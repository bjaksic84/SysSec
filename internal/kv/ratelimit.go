package kv

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Limit is a fixed-window rate limit: Max events per Window.
type Limit struct {
	Scope  string // in the key, and the metric's scope label: "login_email"
	Max    int64
	Window time.Duration
}

// Limiter counts events per limit and value in fixed windows, under
// rl:{scope}:{key}:{window} (spec section 5). The key is an HMAC of the
// value, so no email or IP address is stored in Valkey (spec section 7,
// D-051).
type Limiter struct {
	c       *Client
	macKey  []byte
	now     func() time.Time
	timeout time.Duration // per call: request contexts have no deadline
}

// limiterTimeout bounds every limiter call (CLAUDE.md: a deadline on every
// Valkey call).
const limiterTimeout = 2 * time.Second

// NewLimiter derives the HMAC key from secret, the first GLAS_SECRET_KEYS
// key, so the rate-limit keys never use the signing key itself. Rotating the
// secret resets every count.
func NewLimiter(c *Client, secret []byte) *Limiter {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("glas/ratelimit/v1"))
	return &Limiter{c: c, macKey: mac.Sum(nil), now: time.Now, timeout: limiterTimeout}
}

// Hit counts one event and returns the window's count so far, including this
// one, and the time until the window ends.
func (l *Limiter) Hit(ctx context.Context, lim Limit, value string) (int64, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	key, retry := l.key(lim, value, l.now())
	var incr *redis.IntCmd
	_, err := l.c.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		incr = p.Incr(ctx, key)
		p.ExpireNX(ctx, key, lim.Window) // EXPIRE … NX: Valkey 7.0 and later
		return nil
	})
	if err != nil {
		return 0, 0, fmt.Errorf("rate limit %s: %w", lim.Scope, err)
	}
	return incr.Val(), retry, nil
}

// Count returns the window's count without counting an event.
func (l *Limiter) Count(ctx context.Context, lim Limit, value string) (int64, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	key, retry := l.key(lim, value, l.now())
	n, err := l.c.rdb.Get(ctx, key).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, retry, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("rate limit %s: %w", lim.Scope, err)
	}
	return n, retry, nil
}

// Reset deletes the window's count.
func (l *Limiter) Reset(ctx context.Context, lim Limit, value string) error {
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	key, _ := l.key(lim, value, l.now())
	if err := l.c.rdb.Del(ctx, key).Err(); err != nil {
		return fmt.Errorf("rate limit %s: %w", lim.Scope, err)
	}
	return nil
}

// key builds the window's key, and returns the time left in the window.
func (l *Limiter) key(lim Limit, value string, now time.Time) (string, time.Duration) {
	mac := hmac.New(sha256.New, l.macKey)
	mac.Write([]byte(lim.Scope))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	secs := int64(lim.Window / time.Second)
	window := now.Unix() / secs
	retry := time.Duration((window+1)*secs-now.Unix()) * time.Second
	return l.c.Key("rl", lim.Scope, hex.EncodeToString(mac.Sum(nil)[:16]), strconv.FormatInt(window, 10)), retry
}
