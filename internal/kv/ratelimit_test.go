package kv

import (
	"context"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/config"
)

func newTestLimiter(t *testing.T, secret string) *Limiter {
	t.Helper()
	c, err := Open(config.Secret("redis://127.0.0.1:1/0"), "glas:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return NewLimiter(c, []byte(secret))
}

var loginEmail = Limit{Scope: "login_email", Max: 5, Window: 15 * time.Minute}

// Spec section 5: rl:{scope}:{key}:{window}. The key is an HMAC, so no email
// or IP address is stored in Valkey (spec section 7, D-051).
func TestLimitKey(t *testing.T) {
	t.Parallel()
	l := newTestLimiter(t, strings.Repeat("k", 32))
	at := time.Unix(1_800_000_123, 0)
	key, retry := l.key(loginEmail, "ana@example.org", at)
	want := regexp.MustCompile(`^glas:rl:login_email:[0-9a-f]{32}:2000000$`)
	if !want.MatchString(key) {
		t.Errorf("key = %q, want %s", key, want)
	}
	if strings.Contains(key, "ana") || strings.Contains(key, "example") {
		t.Errorf("key %q carries the raw value", key)
	}
	// 1_800_000_123 is 123 s into window 2_000_000, which ends 777 s later.
	if retry != 777*time.Second {
		t.Errorf("retry after = %v, want 777s", retry)
	}

	same, _ := l.key(loginEmail, "ana@example.org", at.Add(time.Minute))
	nextWindow, _ := l.key(loginEmail, "ana@example.org", at.Add(15*time.Minute))
	otherScope, _ := l.key(Limit{Scope: "login_ip", Max: 1, Window: 15 * time.Minute}, "ana@example.org", at)
	otherValue, _ := l.key(loginEmail, "bo@example.org", at)
	otherSecret, _ := newTestLimiter(t, strings.Repeat("x", 32)).key(loginEmail, "ana@example.org", at)
	if same != key {
		t.Error("one window gave two keys")
	}
	for name, k := range map[string]string{"next window": nextWindow, "other scope": otherScope, "other value": otherValue, "other secret": otherSecret} {
		if k == key {
			t.Errorf("%s gave the same key", name)
		}
	}
}

// Every Valkey call has a deadline (CLAUDE.md): request contexts have none,
// so the limiter sets its own. Here a server accepts and never answers.
func TestLimiterCallsHaveADeadline(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
		}
	}()
	c, err := Open(config.Secret("redis://"+ln.Addr().String()+"/0"), "glas:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	l := NewLimiter(c, []byte(strings.Repeat("k", 32)))
	l.timeout = 200 * time.Millisecond
	for name, call := range map[string]func() error{
		"Hit":   func() error { _, _, err := l.Hit(context.Background(), loginEmail, "a"); return err },
		"Count": func() error { _, _, err := l.Count(context.Background(), loginEmail, "a"); return err },
		"Reset": func() error { return l.Reset(context.Background(), loginEmail, "a") },
	} {
		start := time.Now()
		err := call()
		if elapsed := time.Since(start); err == nil || elapsed > 2*time.Second {
			t.Errorf("%s with no deadline of its own: %v after %v; want an error within the limiter's timeout", name, err, elapsed)
		}
	}
}
