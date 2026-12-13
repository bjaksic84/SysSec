// Package auth signs lecturers and admins in and out: password hashes,
// sessions in Valkey, the login and logout handlers, and the middleware that
// puts the signed-in user into a request's context (spec section 7).
//
// Nothing here logs or returns a password, a session token, an email address
// or an IP address.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Params are argon2id's cost parameters.
type Params struct {
	Memory  uint32 // KiB
	Time    uint32 // iterations
	Threads uint8  // parallelism
}

// DefaultParams are the OWASP Password Storage Cheat Sheet's argon2id
// minimum of 19 MiB, 2 iterations and 1 thread (Q10, D-050).
var DefaultParams = Params{Memory: 19456, Time: 2, Threads: 1}

// Password rules (D-050), from OWASP's Authentication Cheat Sheet: without
// MFA, under 15 characters is weak, and the maximum should be at least 64.
const (
	MinPasswordLen = 15
	MaxPasswordLen = 128
)

const (
	saltLen = 16
	keyLen  = 32

	// Limits on parameters read from a stored hash, so a corrupt row can't
	// make one login allocate gigabytes.
	maxMemory  = 256 << 10 // KiB, 256 MiB
	maxTime    = 16
	maxThreads = 16
)

// ErrMalformedHash means a stored hash isn't one Glas wrote.
var ErrMalformedHash = errors.New("auth: malformed password hash")

// CheckPassword applies the password rules: 15 to 128 characters, any
// characters, no composition rules.
func CheckPassword(password string) error {
	n := utf8.RuneCountInString(password)
	switch {
	case !utf8.ValidString(password):
		return errors.New("the password isn't valid UTF-8")
	case n < MinPasswordLen:
		return fmt.Errorf("the password has %d characters; at least %d are needed", n, MinPasswordLen)
	case n > MaxPasswordLen:
		return fmt.Errorf("the password has %d characters; at most %d are allowed", n, MaxPasswordLen)
	}
	return nil
}

// Hasher hashes and verifies passwords with argon2id.
type Hasher struct {
	params Params
	dummy  string        // a hash of a random password, for unknown emails
	slots  chan struct{} // at most maxHashes run at once
	hashes atomic.Int64
}

// maxHashes caps the argon2id runs one process makes at once. Each takes
// Params.Memory, 19 MiB at the defaults, and the login limits count attempts
// over 15 minutes, not at one moment, so without the cap a burst of logins
// could take gigabytes (D-050, D-152). A login waits for a slot.
const maxHashes = 4

// NewHasher returns a Hasher with these parameters. It hashes one random
// password, for VerifyDummy.
func NewHasher(p Params) (*Hasher, error) {
	if p.Memory < 8*uint32(p.Threads) || p.Time < 1 || p.Threads < 1 {
		return nil, fmt.Errorf("auth: invalid argon2id parameters %+v", p)
	}
	h := &Hasher{params: p, slots: make(chan struct{}, maxHashes)}
	h.dummy = h.encode(p, randomBytes(saltLen), rand.Text())
	return h, nil
}

// Hashes counts every argon2id run since the Hasher was made.
func (h *Hasher) Hashes() int64 { return h.hashes.Load() }

// Hash returns the PHC string of password with the current parameters:
// $argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>.
func (h *Hasher) Hash(password string) string {
	return h.encode(h.params, randomBytes(saltLen), password)
}

// Verify reports whether password matches encoded, with the parameters
// encoded names.
func (h *Hasher) Verify(password, encoded string) (bool, error) {
	p, salt, want, err := decode(encoded)
	if err != nil {
		return false, err
	}
	got := h.key(p, salt, password, uint32(len(want))) //nolint:gosec // G115: decode caps the key at 64 bytes.
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// VerifyDummy runs one argon2id against a hash no password matches. Login
// calls it for an unknown email, so both paths cost the same (spec section 7).
func (h *Hasher) VerifyDummy(password string) error {
	_, err := h.Verify(password, h.dummy)
	return err
}

func (h *Hasher) key(p Params, salt []byte, password string, n uint32) []byte {
	h.slots <- struct{}{}
	defer func() { <-h.slots }()
	h.hashes.Add(1)
	return argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, n)
}

func (h *Hasher) encode(p Params, salt []byte, password string) string {
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads,
		b64.EncodeToString(salt), b64.EncodeToString(h.key(p, salt, password, keyLen)))
}

// decode parses a PHC string written by encode.
func decode(encoded string) (Params, []byte, []byte, error) {
	var p Params
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return p, nil, nil, ErrMalformedHash
	}
	fields := strings.Split(parts[3], ",")
	if len(fields) != 3 {
		return p, nil, nil, ErrMalformedHash
	}
	var vals [3]uint64
	for i, prefix := range []string{"m=", "t=", "p="} {
		v, ok := strings.CutPrefix(fields[i], prefix)
		n, err := strconv.ParseUint(v, 10, 32)
		if !ok || err != nil {
			return p, nil, nil, ErrMalformedHash
		}
		vals[i] = n
	}
	if vals[1] < 1 || vals[1] > maxTime || vals[2] < 1 || vals[2] > maxThreads || vals[0] < 8*vals[2] || vals[0] > maxMemory {
		return p, nil, nil, ErrMalformedHash
	}
	p = Params{Memory: uint32(vals[0]), Time: uint32(vals[1]), Threads: uint8(vals[2])} //nolint:gosec // G115: each is range-checked above.
	salt, err1 := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	key, err2 := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(salt) < 8 || len(key) < 16 || len(key) > 64 {
		return p, nil, nil, ErrMalformedHash
	}
	return p, salt, key, nil
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (Go 1.24 and later)
	return b
}
