//go:build integration

package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/testenv"
)

func valkey(t *testing.T) (*kv.Client, string) {
	t.Helper()
	prefix := testenv.RedisPrefix(t)
	c, err := kv.Open(config.Secret(testenv.RedisURL(t)), prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, prefix
}

func tctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

// everything returns every key and every value under the prefix, so a test
// can look for a token anywhere in Valkey.
func everything(t *testing.T, c *kv.Client, prefix string) string {
	t.Helper()
	var b strings.Builder
	keys, err := c.Redis().Keys(tctx(t), prefix+"*").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		b.WriteString(k + "\n")
		switch typ, _ := c.Redis().Type(tctx(t), k).Result(); typ {
		case "hash":
			for f, v := range c.Redis().HGetAll(tctx(t), k).Val() {
				b.WriteString(f + "=" + v + "\n")
			}
		case "set":
			b.WriteString(strings.Join(c.Redis().SMembers(tctx(t), k).Val(), "\n") + "\n")
		default:
			b.WriteString(c.Redis().Get(tctx(t), k).Val() + "\n")
		}
	}
	return b.String()
}

// Spec section 7: 32 random bytes in the cookie; Valkey stores only the
// SHA-256, for the session TTL, renewed on use (D-049).
func TestSessionCreateAndLookup(t *testing.T) {
	t.Parallel()
	c, prefix := valkey(t)
	s := NewSessions(c, 12*time.Hour)
	token, err := s.Create(tctx(t), store.User{ID: "user-1"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 32 {
		t.Fatalf("token %d characters, decodes to %d bytes (%v); want 32 bytes of base64url", len(token), len(raw), err)
	}
	sum := sha256.Sum256(raw)
	key := prefix + "auth:" + hex.EncodeToString(sum[:])
	fields, err := c.Redis().HGetAll(tctx(t), key).Result()
	if err != nil || fields["user_id"] != "user-1" || !regexp.MustCompile(`^\d+$`).MatchString(fields["created_at"]) {
		t.Errorf("HGETALL %s = %v, %v", key, fields, err)
	}
	if ttl := c.Redis().PTTL(tctx(t), key).Val(); ttl <= 12*time.Hour-time.Minute || ttl > 12*time.Hour {
		t.Errorf("session TTL = %v, want about 12h", ttl)
	}
	if strings.Contains(everything(t, c, prefix), token) {
		t.Error("the raw token is stored in Valkey; only its SHA-256 may be")
	}

	// Lookup renews the TTL.
	if err := c.Redis().PExpire(tctx(t), key, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lookup(tctx(t), token); err != nil || got.UserID != "user-1" {
		t.Fatalf("Lookup() = %q, %v", got.UserID, err)
	}
	if ttl := c.Redis().PTTL(tctx(t), key).Val(); ttl <= 12*time.Hour-time.Minute {
		t.Errorf("TTL after Lookup = %v; want it renewed to about 12h", ttl)
	}
}

func TestSessionLookupRejectsUnknownTokens(t *testing.T) {
	t.Parallel()
	c, _ := valkey(t)
	s := NewSessions(c, time.Hour)
	unknown := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	for name, token := range map[string]string{
		"unknown":     unknown,
		"empty":       "",
		"short":       "abc",
		"not base64":  strings.Repeat("!", 43),
		"padded":      unknown + "=",
		"wrong bytes": base64.RawURLEncoding.EncodeToString(make([]byte, 31)),
	} {
		if _, err := s.Lookup(tctx(t), token); !errors.Is(err, ErrNoSession) {
			t.Errorf("%s token: Lookup() = %v, want ErrNoSession", name, err)
		}
	}
}

func TestSessionExpires(t *testing.T) {
	t.Parallel()
	c, _ := valkey(t)
	s := NewSessions(c, 300*time.Millisecond)
	token, err := s.Create(tctx(t), store.User{ID: "user-1"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	if _, err := s.Lookup(tctx(t), token); !errors.Is(err, ErrNoSession) {
		t.Errorf("Lookup() after the TTL = %v, want ErrNoSession", err)
	}
}

// Logout deletes one session, and only that one.
func TestSessionDelete(t *testing.T) {
	t.Parallel()
	c, _ := valkey(t)
	s := NewSessions(c, time.Hour)
	var a []string
	for range 3 {
		token, err := s.Create(tctx(t), store.User{ID: "user-a"})
		if err != nil {
			t.Fatal(err)
		}
		a = append(a, token)
	}
	b, err := s.Create(tctx(t), store.User{ID: "user-b"})
	if err != nil {
		t.Fatal(err)
	}

	if err := s.Delete(tctx(t), a[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(tctx(t), a[0]); !errors.Is(err, ErrNoSession) {
		t.Errorf("Lookup() after Delete = %v, want ErrNoSession", err)
	}
	if got, err := s.Lookup(tctx(t), a[1]); err != nil || got.UserID != "user-a" {
		t.Errorf("user-a's other session after Delete = %q, %v", got.UserID, err)
	}
	if err := s.Delete(tctx(t), a[0]); err != nil {
		t.Errorf("deleting a deleted session = %v, want nil", err)
	}

	if got, err := s.Lookup(tctx(t), b); err != nil || got.UserID != "user-b" {
		t.Errorf("user-b's session after Delete = %q, %v", got.UserID, err)
	}
}
