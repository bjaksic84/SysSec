package rooms

import (
	"regexp"
	"strings"
	"testing"
)

// Plan S1d, check 1 (spec section 2): six characters from an alphabet
// without look-alikes, no 0, O, 1, I or L, matching the database's CHECK.
func TestNewCode(t *testing.T) {
	t.Parallel()
	valid := regexp.MustCompile(`^[A-HJKMNP-Z2-9]{6}$`) // migrations/00002_rooms.sql
	if len(CodeAlphabet) != 31 || strings.ContainsAny(CodeAlphabet, "0O1IL") {
		t.Fatalf("CodeAlphabet = %q", CodeAlphabet)
	}
	seen := map[rune]int{}
	codes := map[string]bool{}
	for range 10_000 {
		c := NewCode()
		if !valid.MatchString(c) {
			t.Fatalf("NewCode() = %q, not six characters from the alphabet", c)
		}
		codes[c] = true
		for _, r := range c {
			seen[r]++
		}
	}
	if len(seen) != len(CodeAlphabet) {
		t.Errorf("10,000 codes used %d of the %d characters", len(seen), len(CodeAlphabet))
	}
	if len(codes) < 9_990 {
		t.Errorf("10,000 codes held only %d distinct ones", len(codes))
	}
}

// Plan S2b, check 1 (decision 9, D-085): a typed code is trimmed, spaces and
// hyphens are removed, and it's upper-cased; then it must be six characters
// of the alphabet. Only ASCII letters change case, so no other script maps
// onto the alphabet.
func TestNormalizeCode(t *testing.T) {
	t.Parallel()
	longS := string(rune(0x17f))  // LATIN SMALL LETTER LONG S, which upper-cases to S
	fullA := string(rune(0xff21)) // FULLWIDTH LATIN CAPITAL LETTER A
	nbsp := string(rune(0xa0))    // NO-BREAK SPACE
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"ABCDEF", "ABCDEF", true},
		{"abcdef", "ABCDEF", true},
		{" abc-def ", "ABCDEF", true},
		{"ABC DEF", "ABCDEF", true},
		{"a-b-c d e f", "ABCDEF", true},
		{"\tK7MXQ2\n", "K7MXQ2", true},
		{"ABC" + nbsp + "DEF", "ABCDEF", true},
		{"", "", false},
		{"ABCDE", "", false},
		{"ABCDEFG", "", false},
		{"ABCDE0", "", false}, // 0, O, 1, I and L aren't in the alphabet
		{"ABCDEO", "", false},
		{"abcde1", "", false},
		{"abcdei", "", false},
		{"abcdel", "", false},
		{"ABCDE_", "", false},
		{"ABCDE" + longS, "", false},
		{fullA + "BCDEF", "", false},
		{"ABC/EF", "", false},
	}
	for _, tt := range tests {
		got, ok := NormalizeCode(tt.in)
		if ok != tt.ok || (ok && got != tt.want) {
			t.Errorf("NormalizeCode(%q) = %q, %v; want %q, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}
