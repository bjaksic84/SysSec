//go:build integration

package kv_test

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/testenv"
)

func open(t *testing.T, u, prefix string) *kv.Client {
	t.Helper()
	c, err := kv.Open(config.Secret(u), prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

// Keys written through Key land under the prefix.
func TestKeyRoundTrip(t *testing.T) {
	t.Parallel()
	prefix := testenv.RedisPrefix(t)
	c := open(t, testenv.RedisURL(t), prefix)
	if err := c.Ping(ctx(t)); err != nil {
		t.Fatalf("Ping against a running Valkey: %v", err)
	}
	if err := c.Redis().Set(ctx(t), c.Key("probe"), "1", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Redis().Get(ctx(t), prefix+"probe").Result(); err != nil || got != "1" {
		t.Errorf("GET %sprobe = %q, %v; want 1", prefix, got, err)
	}
}

// Plan S1a, check 5, at the client level: Ping answers with fixed text, and
// never with a password.
func TestPingFailures(t *testing.T) {
	t.Parallel()
	u, err := url.Parse(testenv.RedisURL(t))
	if err != nil {
		t.Fatal("GLAS_TEST_REDIS_URL doesn't parse")
	}
	password, _ := u.User.Password()
	const wrong = "wrong-Pa55word-xyz"
	badPassword := *u
	badPassword.User = url.UserPassword("", wrong)
	noPassword := *u
	noPassword.User = nil
	closedPort := *u
	closedPort.Host = "127.0.0.1:1"

	tests := []struct {
		name string
		url  url.URL
		want string
	}{
		{"wrong password", badPassword, "authentication failed"},
		{"no password", noPassword, "authentication failed"},
		{"closed port", closedPort, "connection failed"},
	}
	for _, tt := range tests {
		err := open(t, tt.url.String(), "glas:").Ping(ctx(t))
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
