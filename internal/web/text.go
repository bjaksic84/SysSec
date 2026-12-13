package web

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// CleanText is the one rule for free text that a page or the projector shows:
// a room title, a poll question, an option label (D-074, D-081). It trims s
// and reports whether the result has 1 to max characters, is valid UTF-8, has
// no unsafe characters, and has something visible.
func CleanText(s string, max int) (string, bool) {
	s = strings.TrimSpace(s)
	n := utf8.RuneCountInString(s)
	return s, n >= 1 && n <= max && utf8.ValidString(s) && !strings.ContainsFunc(s, unsafeRune) &&
		strings.ContainsFunc(s, visible)
}

// unsafeRune is a control character, which Postgres refuses (NUL) or a
// projector shows as junk, or an invisible format character (category Cf),
// such as a bidi control, which can reorder the text around it, or a
// zero-width space, which makes two labels look the same. The zero-width
// joiner and non-joiner (emoji, some scripts) and the soft hyphen (pasted
// from word processors) are allowed.
func unsafeRune(r rune) bool {
	return unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != 0x200C && r != 0x200D && r != 0x00AD)
}

// visible is a letter, mark, digit, punctuation or symbol.
func visible(r rune) bool {
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S)
}
