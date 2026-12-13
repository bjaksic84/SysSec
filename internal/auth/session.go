package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/store"
)

// valkeyTimeout bounds every session call: request contexts have no deadline
// of their own, and every Valkey call needs one (CLAUDE.md).
const valkeyTimeout = 2 * time.Second

const tokenBytes = 32

// ErrNoSession means the token is malformed, unknown or expired.
var ErrNoSession = errors.New("auth: no session")

// Sessions keeps lecturer sessions in Valkey (spec sections 5 and 7, D-049):
//
//	auth:{hex SHA-256 of the token}  hash: user_id, created_at (Unix seconds),
//	                                 valid_after (Unix microseconds, D-060)
//
// It expires after the session TTL, renewed on use. The token itself is
// never stored, so a copy of Valkey holds no usable session.
type Sessions struct {
	kv  *kv.Client
	ttl time.Duration
}

// NewSessions keeps sessions for ttl (GLAS_SESSION_TTL) after their last use.
func NewSessions(c *kv.Client, ttl time.Duration) *Sessions {
	return &Sessions{kv: c, ttl: ttl}
}

// Session is what Valkey holds for a token.
type Session struct {
	UserID string
	// ValidAfter is the user's sessions_valid_after as the sign-in read it,
	// in Unix microseconds, or "" while it was NULL. Sessions S1b created
	// have none.
	ValidAfter string
}

// Create starts a session for u and returns its token, for the cookie. The
// session carries u's sessions_valid_after, which must come from the same
// read of the user as the password hash the login verified (D-060).
func (s *Sessions) Create(ctx context.Context, u store.User) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, valkeyTimeout)
	defer cancel()
	raw := randomBytes(tokenBytes)
	h := hashToken(raw)
	key := s.kv.Key("auth", h)
	fields := []any{"user_id", u.ID, "created_at", strconv.FormatInt(time.Now().Unix(), 10)}
	if st := stamp(u); st != "" {
		fields = append(fields, "valid_after", st)
	}
	_, err := s.kv.Redis().TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HSet(ctx, key, fields...)
		p.PExpire(ctx, key, s.ttl)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// Lookup returns the session and renews it.
func (s *Sessions) Lookup(ctx context.Context, token string) (Session, error) {
	h, ok := tokenHash(token)
	if !ok {
		return Session{}, ErrNoSession
	}
	ctx, cancel := context.WithTimeout(ctx, valkeyTimeout)
	defer cancel()
	key := s.kv.Key("auth", h)
	vals, err := s.kv.Redis().HMGet(ctx, key, "user_id", "valid_after").Result()
	if err != nil {
		return Session{}, fmt.Errorf("look up session: %w", err)
	}
	userID, _ := vals[0].(string) // nil for a missing key or field
	if userID == "" {
		return Session{}, ErrNoSession
	}
	validAfter, _ := vals[1].(string)
	if err := s.kv.Redis().PExpire(ctx, key, s.ttl).Err(); err != nil {
		return Session{}, fmt.Errorf("renew session: %w", err)
	}
	return Session{UserID: userID, ValidAfter: validAfter}, nil
}

// ValidFor reports whether the session still belongs to u: it carries u's
// current sessions_valid_after. A password reset moves that, so every
// session from before it ends, whatever Valkey still holds (D-060).
func (s Session) ValidFor(u store.User) bool {
	return s.UserID == u.ID && s.ValidAfter == stamp(u)
}

// stamp is u's sessions_valid_after in Unix microseconds, the column's
// resolution, or "" while it's NULL.
func stamp(u store.User) string {
	if u.SessionsValidAfter == nil {
		return ""
	}
	return strconv.FormatInt(u.SessionsValidAfter.UnixMicro(), 10)
}

// Delete ends one session. Ending one that's gone already is not an error.
func (s *Sessions) Delete(ctx context.Context, token string) error {
	h, ok := tokenHash(token)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, valkeyTimeout)
	defer cancel()
	if err := s.kv.Redis().Del(ctx, s.kv.Key("auth", h)).Err(); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// tokenHash checks a cookie's token and returns its hash, the key part.
func tokenHash(token string) (string, bool) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != tokenBytes {
		return "", false
	}
	return hashToken(raw), true
}

func hashToken(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
