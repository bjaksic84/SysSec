package auth

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

// cheap keeps -race runs fast; TestHashFormat pins the real parameters.
var cheap = Params{Memory: 64, Time: 1, Threads: 1}

func newHasher(t *testing.T, p Params) *Hasher {
	t.Helper()
	h, err := NewHasher(p)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Spec section 7 and Q10: argon2id, m=19456 KiB, t=2, p=1, as a PHC string
// with unpadded standard base64 (C2SP PHC spec): a 16-byte salt is 22
// characters and a 32-byte key 43.
func TestHashFormat(t *testing.T) {
	t.Parallel()
	if DefaultParams != (Params{Memory: 19456, Time: 2, Threads: 1}) {
		t.Fatalf("DefaultParams = %+v, want OWASP's m=19456, t=2, p=1", DefaultParams)
	}
	h := newHasher(t, DefaultParams)
	got := h.Hash("correct horse battery staple")
	want := regexp.MustCompile(`^\$argon2id\$v=19\$m=19456,t=2,p=1\$[A-Za-z0-9+/]{22}\$[A-Za-z0-9+/]{43}$`)
	if !want.MatchString(got) {
		t.Errorf("Hash() = %q, want the PHC format %s", got, want)
	}
	if ok, err := h.Verify("correct horse battery staple", got); !ok || err != nil {
		t.Errorf("Verify(own hash) = %v, %v; want true, nil", ok, err)
	}
}

func TestVerify(t *testing.T) {
	t.Parallel()
	h := newHasher(t, cheap)
	a := h.Hash("a long enough password")
	b := h.Hash("a long enough password")
	if a == b {
		t.Error("two hashes of one password are equal; the salt isn't random")
	}
	tests := []struct {
		password string
		want     bool
	}{
		{"a long enough password", true},
		{"a long enough Password", false},
		{"a long enough password ", false},
		{"", false},
	}
	for _, tt := range tests {
		if ok, err := h.Verify(tt.password, a); ok != tt.want || err != nil {
			t.Errorf("Verify(%q) = %v, %v; want %v", tt.password, ok, err, tt.want)
		}
	}
}

func TestVerifyRejectsMalformedHashes(t *testing.T) {
	t.Parallel()
	h := newHasher(t, cheap)
	good := h.Hash("a long enough password")
	parts := strings.Split(good, "$")
	bad := map[string]string{
		"empty":           "",
		"argon2i":         strings.Replace(good, "$argon2id$", "$argon2i$", 1),
		"version 16":      strings.Replace(good, "$v=19$", "$v=16$", 1),
		"missing hash":    strings.Join(parts[:5], "$"),
		"bad base64":      strings.Join(append(parts[:4:4], "!!!!", parts[5]), "$"),
		"padded base64":   strings.Join(append(parts[:5:5], parts[5]+"="), "$"),
		"absurd memory":   strings.Replace(good, "m=64,", "m=4294967295,", 1),
		"zero time":       strings.Replace(good, "t=1,", "t=0,", 1),
		"extra parameter": strings.Replace(good, ",p=1$", ",p=1,x=2$", 1),
	}
	for name, encoded := range bad {
		if ok, err := h.Verify("a long enough password", encoded); ok || !errors.Is(err, ErrMalformedHash) {
			t.Errorf("%s: Verify() = %v, %v; want false, ErrMalformedHash", name, ok, err)
		}
	}
}

// OWASP's Authentication Cheat Sheet: without MFA, under 15 characters is
// weak; allow at least 64. Characters, not bytes (D-050).
func TestCheckPassword(t *testing.T) {
	t.Parallel()
	tests := []struct {
		password string
		ok       bool
	}{
		{strings.Repeat("a", 14), false},
		{strings.Repeat("a", 15), true},
		{strings.Repeat("é", 15), true},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false},
		{strings.Repeat("é", 100), true}, // 200 bytes, 100 characters
	}
	for _, tt := range tests {
		if err := CheckPassword(tt.password); (err == nil) != tt.ok {
			t.Errorf("CheckPassword(%d characters, %d bytes) = %v, want ok %v",
				len([]rune(tt.password)), len(tt.password), err, tt.ok)
		}
	}
}

// An unknown email costs one argon2id too (spec section 7: similar timing),
// and Hashes counts it.
func TestVerifyDummyCostsOneHash(t *testing.T) {
	t.Parallel()
	h := newHasher(t, cheap)
	before := h.Hashes()
	if err := h.VerifyDummy("anything at all here"); err != nil {
		t.Fatal(err)
	}
	if got := h.Hashes() - before; got != 1 {
		t.Errorf("VerifyDummy ran %d hashes, want 1", got)
	}
}

// D-152 review: at most maxHashes argon2id runs at once, so a burst of
// logins can't take more than maxHashes times Params.Memory.
func TestHashesAreCapped(t *testing.T) {
	t.Parallel()
	h := newHasher(t, cheap)
	for range maxHashes {
		h.slots <- struct{}{} // every slot taken, as by logins in flight
	}
	done := make(chan struct{})
	go func() { h.Hash("a long enough password"); close(done) }()
	select {
	case <-done:
		t.Fatal("a hash ran with every slot taken")
	case <-time.After(50 * time.Millisecond):
	}
	<-h.slots
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the hash didn't run once a slot came free")
	}
}
