//go:build integration

package kv

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/testenv"
)

func limiter(t *testing.T) (*Limiter, *Client, string) {
	t.Helper()
	prefix := testenv.RedisPrefix(t)
	c, err := Open(config.Secret(testenv.RedisURL(t)), prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return NewLimiter(c, []byte(strings.Repeat("s", 32))), c, prefix
}

func tctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestLimiterCountsHitsInAWindow(t *testing.T) {
	t.Parallel()
	l, c, prefix := limiter(t)
	for want := int64(1); want <= 3; want++ {
		n, retry, err := l.Hit(tctx(t), loginEmail, "ana@example.org")
		if err != nil || n != want || retry <= 0 || retry > loginEmail.Window {
			t.Fatalf("Hit #%d = %d, %v, %v", want, n, retry, err)
		}
	}
	if n, _, err := l.Count(tctx(t), loginEmail, "ana@example.org"); err != nil || n != 3 {
		t.Errorf("Count = %d, %v; want 3, and no hit counted", n, err)
	}
	if n, _, _ := l.Count(tctx(t), loginEmail, "bo@example.org"); n != 0 {
		t.Errorf("another value's count = %d, want 0", n)
	}

	// The key expires with its window, and holds no raw value.
	keys, err := c.Redis().Keys(tctx(t), prefix+"rl:*").Result()
	if err != nil || len(keys) != 1 {
		t.Fatalf("rate-limit keys = %v, %v; want one", keys, err)
	}
	if strings.Contains(keys[0], "ana") {
		t.Errorf("key %q carries the email", keys[0])
	}
	ttl, err := c.Redis().TTL(tctx(t), keys[0]).Result()
	if err != nil || ttl <= 0 || ttl > loginEmail.Window {
		t.Errorf("TTL = %v, %v; want (0, %v]", ttl, err, loginEmail.Window)
	}

	if err := l.Reset(tctx(t), loginEmail, "ana@example.org"); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := l.Count(tctx(t), loginEmail, "ana@example.org"); n != 0 {
		t.Errorf("Count after Reset = %d, want 0", n)
	}
}

// A new window starts from zero.
func TestLimiterWindowsRollOver(t *testing.T) {
	t.Parallel()
	l, _, _ := limiter(t)
	now := time.Unix(1_800_000_000, 0)
	l.now = func() time.Time { return now }
	for range 5 {
		if _, _, err := l.Hit(tctx(t), loginEmail, "ana@example.org"); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(loginEmail.Window)
	if n, _, _ := l.Count(tctx(t), loginEmail, "ana@example.org"); n != 0 {
		t.Errorf("Count in the next window = %d, want 0", n)
	}
}

// INCR is atomic: 50 concurrent hits count 50.
func TestLimiterConcurrentHits(t *testing.T) {
	t.Parallel()
	l, _, _ := limiter(t)
	ip := Limit{Scope: "login_ip", Max: 50, Window: 15 * time.Minute}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if _, _, err := l.Hit(tctx(t), ip, "198.51.100.9"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n, _, _ := l.Count(tctx(t), ip, "198.51.100.9"); n != 50 {
		t.Errorf("Count after 50 concurrent hits = %d", n)
	}
}
