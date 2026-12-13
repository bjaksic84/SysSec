package kv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/bjaksic84/glas/internal/config"
)

func TestKeysCarryThePrefix(t *testing.T) {
	t.Parallel()
	c, err := Open(config.Secret("redis://:pw@127.0.0.1:6379/0"), "glas:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if got, want := c.Key("auth", "ab12"), "glas:auth:ab12"; got != want {
		t.Errorf("Key() = %q, want %q", got, want)
	}
	if got, want := c.Key("room", "r1", "seq"), "glas:room:r1:seq"; got != want {
		t.Errorf("Key() = %q, want %q", got, want)
	}
}

// go-redis's default "auto" mode sends CLIENT MAINT_NOTIFICATIONS ON, which
// Valkey 7.2 doesn't have (D-041).
func TestMaintenanceNotificationsAreOff(t *testing.T) {
	t.Parallel()
	c, err := Open(config.Secret("redis://127.0.0.1:6379/0"), "glas:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	cfg := c.rdb.Options().MaintNotificationsConfig
	if cfg == nil || cfg.Mode != maintnotifications.ModeDisabled {
		t.Errorf("MaintNotificationsConfig = %+v, want mode %q", cfg, maintnotifications.ModeDisabled)
	}
}

func TestInvalidURLIsNotEchoed(t *testing.T) {
	t.Parallel()
	const password = "s3cret-Pa55"
	_, err := Open(config.Secret("redis://:"+password+"@127.0.0.1:6379/notanumber"), "glas:")
	if err == nil || strings.Contains(err.Error(), password) {
		t.Errorf("Open() error = %v; want an error without the password", err)
	}
}

// /readyz shows the check's error text (D-025), so it's fixed text (D-040).
func TestPingErrorIsFixedText(t *testing.T) {
	t.Parallel()
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"deadline", context.Background(), fmt.Errorf("read: %w", context.DeadlineExceeded), "no answer in time"},
		{"probe gave up", expired, errors.New("anything"), "no answer in time"},
		{"no password sent", context.Background(), errors.New("NOAUTH Authentication required."), "authentication failed"},
		{"wrong password", context.Background(), errors.New("WRONGPASS invalid username-password pair or user is disabled."), "authentication failed"},
		{"anything else", context.Background(), errors.New("dial tcp 10.0.0.7:6379: connect: connection refused"), "connection failed"},
	}
	for _, tt := range tests {
		got := pingError(tt.ctx, tt.err)
		if got == nil || got.Error() != tt.want {
			t.Errorf("%s: pingError() = %v, want %q", tt.name, got, tt.want)
		}
	}
}

// go-redis's own messages go to the JSON log on stdout, not to stderr.
func TestLoggerWritesJSON(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l := logger{slog.New(slog.NewJSONHandler(&buf, nil))}
	l.Printf(context.Background(), "connection pool: %s", "retrying")
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("not one JSON line: %q", buf.String())
	}
	if rec["msg"] != "connection pool: retrying" || rec["source"] != "go-redis" || rec["level"] != "WARN" {
		t.Errorf("log record = %v", rec)
	}
}

// Every Valkey call must end at its context's deadline (CLAUDE.md). go-redis
// ignores the context on reads and writes unless ContextTimeoutEnabled is set,
// and falls back to its 5 s ReadTimeout. Here a server accepts the connection
// and never answers.
func TestPingEndsAtTheContextDeadline(t *testing.T) {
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
			defer func() { _ = conn.Close() }() // held open, never answered
		}
	}()

	c, err := Open(config.Secret("redis://"+ln.Addr().String()+"/0"), "glas:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = c.Ping(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Ping took %v with a 200ms deadline; go-redis isn't honouring the context", elapsed)
	}
	if err == nil || err.Error() != "no answer in time" {
		t.Errorf("Ping() = %v, want \"no answer in time\"", err)
	}
}
