package rooms

import (
	"crypto/rand"
	"strings"
	"unicode"
)

// CodeAlphabet is the join code's alphabet: A to Z and 2 to 9 without the
// look-alikes 0, O, 1, I and L (spec section 2). migrations/00002_rooms.sql
// checks the same set.
const CodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// codeLen is a join code's length.
const codeLen = 6

// NewCode returns a random join code from crypto/rand. Bytes of 248 and up
// are drawn again, so each of the 31 characters is equally likely (D-070).
func NewCode() string {
	const limit = 256 - 256%len(CodeAlphabet) // 248
	out := make([]byte, 0, codeLen)
	buf := make([]byte, 16)
	for len(out) < codeLen {
		_, _ = rand.Read(buf) // never fails (crypto/rand, Go 1.24 and later)
		for _, b := range buf {
			if int(b) < limit && len(out) < codeLen {
				out = append(out, CodeAlphabet[int(b)%len(CodeAlphabet)])
			}
		}
	}
	return string(out)
}

// NormalizeCode turns a typed join code into its canonical form: spaces and
// hyphens removed, ASCII letters upper-cased (decision 9, D-085). ok is false
// unless the result is six characters of CodeAlphabet. There's no mapping of
// look-alikes, since 0, O, 1, I and L aren't in the alphabet at all, and no
// other script is folded onto it.
func NormalizeCode(typed string) (code string, ok bool) {
	var b strings.Builder
	for _, r := range typed {
		switch {
		case unicode.IsSpace(r) || r == '-':
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		default:
			b.WriteRune(r)
		}
	}
	code = b.String()
	if len(code) != codeLen {
		return "", false
	}
	for i := range len(code) {
		if !strings.ContainsRune(CodeAlphabet, rune(code[i])) {
			return "", false
		}
	}
	return code, true
}
