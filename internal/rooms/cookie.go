package rooms

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"regexp"
	"strings"
)

// participantID is a participant's ID as Postgres prints it: the only form
// Sign is ever given.
var participantID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ParticipantCookies signs and checks participant cookies (spec section 7,
// decision 8, D-084). The cookie glas_p_{roomID} holds
//
//	<participant id>.<HMAC-SHA256(key, "<room id>.<participant id>")>
//
// with the HMAC in unpadded base64url. The room ID is signed with the
// participant, so a cookie can't be moved to another room. The keys are
// derived from each GLAS_SECRET_KEYS key, so participant cookies never share
// a key with anything else: the first signs, and every one verifies.
type ParticipantCookies struct {
	keys [][]byte
}

// NewParticipantCookies derives one key from each GLAS_SECRET_KEYS key.
func NewParticipantCookies(secretKeys [][]byte) *ParticipantCookies {
	c := &ParticipantCookies{}
	for _, k := range secretKeys {
		mac := hmac.New(sha256.New, k)
		mac.Write([]byte("glas/participant/v1"))
		c.keys = append(c.keys, mac.Sum(nil))
	}
	return c
}

// ParticipantCookieName is the room's participant cookie.
func ParticipantCookieName(roomID string) string { return "glas_p_" + roomID }

// Sign returns the cookie value for a participant of the room, signed with
// the first key.
func (c *ParticipantCookies) Sign(roomID, participantID string) string {
	return participantID + "." + base64.RawURLEncoding.EncodeToString(c.mac(c.keys[0], roomID, participantID))
}

// Verify returns the participant ID that value holds, if it's signed for
// roomID with any of the keys.
func (c *ParticipantCookies) Verify(roomID, value string) (string, bool) {
	id, sig, ok := strings.Cut(value, ".")
	if !ok || !participantID.MatchString(id) {
		return "", false
	}
	got, err := base64.RawURLEncoding.Strict().DecodeString(sig)
	if err != nil || len(got) != sha256.Size {
		return "", false
	}
	for _, k := range c.keys {
		if hmac.Equal(got, c.mac(k, roomID, id)) {
			return id, true
		}
	}
	return "", false
}

func (c *ParticipantCookies) mac(key []byte, roomID, participantID string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(roomID + "." + participantID))
	return m.Sum(nil)
}
