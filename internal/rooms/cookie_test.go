package rooms

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
)

const (
	roomA       = "9a8b7c6d-4b3a-4c5d-8e6f-0a1b2c3d4e5f"
	roomB       = "1a2b3c4d-4b3a-4c5d-8e6f-0a1b2c3d4e5f"
	participant = "2b3c4d5e-4b3a-4c5d-8e6f-0a1b2c3d4e5f"
	other       = "3c4d5e6f-4b3a-4c5d-8e6f-0a1b2c3d4e5f"
)

func keys(names ...string) [][]byte {
	var out [][]byte
	for _, n := range names {
		out = append(out, []byte(strings.Repeat(n, 32)))
	}
	return out
}

// Plan S2b, check 2 (spec section 7, decision 8, D-084): the cookie holds
// the participant ID and an HMAC-SHA256 of the room and the participant, so
// it verifies only for its own room.
func TestParticipantCookies(t *testing.T) {
	t.Parallel()
	c := NewParticipantCookies(keys("a"))
	v := c.Sign(roomA, participant)
	if !strings.HasPrefix(v, participant+".") {
		t.Fatalf("Sign() = %q, want the participant ID, a dot and the signature", v)
	}
	if got, ok := c.Verify(roomA, v); !ok || got != participant {
		t.Fatalf("Verify(its room) = %q, %v; want %q, true", got, ok, participant)
	}
	if got, ok := c.Verify(roomB, v); ok {
		t.Errorf("Verify(another room) = %q, true; a cookie must not move between rooms", got)
	}
	if ParticipantCookieName(roomA) != "glas_p_"+roomA {
		t.Errorf("ParticipantCookieName() = %q", ParticipantCookieName(roomA))
	}
}

// Plan S2b, checks 2 and 3: a changed signature, a changed participant ID,
// another key, a raw key without derivation, and malformed values never
// verify.
func TestParticipantCookieForgeries(t *testing.T) {
	t.Parallel()
	c := NewParticipantCookies(keys("a"))
	v := c.Sign(roomA, participant)
	id, sig, _ := strings.Cut(v, ".")
	flipped := []byte(sig)
	if flipped[3] == 'A' {
		flipped[3] = 'B'
	} else {
		flipped[3] = 'A'
	}
	raw := hmac.New(sha256.New, keys("a")[0]) // the secret itself, not the derived key
	raw.Write([]byte(roomA + "." + participant))
	rawSig := base64.RawURLEncoding.EncodeToString(raw.Sum(nil))
	stdSig := base64.URLEncoding.EncodeToString(mustDecode(t, sig)) // padded

	for name, value := range map[string]string{
		"a changed signature":      id + "." + string(flipped),
		"another participant":      other + "." + sig,
		"the upper-case ID":        strings.ToUpper(id) + "." + sig,
		"signed with another key":  NewParticipantCookies(keys("b")).Sign(roomA, participant),
		"signed with the raw key":  id + "." + rawSig,
		"a padded signature":       id + "." + stdSig,
		"a short signature":        id + "." + sig[:20],
		"no signature":             id + ".",
		"no participant":           "." + sig,
		"no dot":                   id + sig,
		"two dots":                 v + ".x",
		"empty":                    "",
		"not a UUID":               "participant." + sig,
		"the signature only":       sig,
		"a device cookie's layout": id + ".bm9uY2U.1700000000." + sig,
	} {
		if got, ok := c.Verify(roomA, value); ok {
			t.Errorf("%s: Verify() = %q, true; want false", name, got)
		}
	}
}

// Spec section 7: "the first key signs, every key verifies", so keys rotate
// without dropping every participant (D-084).
func TestParticipantCookieRotation(t *testing.T) {
	t.Parallel()
	old := NewParticipantCookies(keys("a")).Sign(roomA, participant)
	rotated := NewParticipantCookies(keys("b", "a"))
	if got, ok := rotated.Verify(roomA, old); !ok || got != participant {
		t.Errorf("a cookie signed with the second key: Verify() = %q, %v; want it to verify", got, ok)
	}
	fresh := rotated.Sign(roomA, participant)
	if _, ok := NewParticipantCookies(keys("b")).Verify(roomA, fresh); !ok {
		t.Error("a new cookie isn't signed with the first key")
	}
	if _, ok := NewParticipantCookies(keys("a")).Verify(roomA, fresh); ok {
		t.Error("a new cookie verifies with the second key alone; it should be signed with the first")
	}
}

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
