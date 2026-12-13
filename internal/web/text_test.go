package web

import (
	"strings"
	"testing"
)

// Plan S2a, check 2, and D-074: free text is trimmed, 1 to max characters,
// and refused with control characters or bidi controls.
func TestCleanText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, in, want string
		max            int
		ok             bool
	}{
		{"plain", "Which law?", "Which law?", 200, true},
		{"trimmed", "  Newton \t\n", "Newton", 80, true},
		{"exactly max characters", strings.Repeat("ž", 80), strings.Repeat("ž", 80), 80, true},
		{"one over max", strings.Repeat("ž", 81), strings.Repeat("ž", 81), 80, false},
		{"empty", "", "", 80, false},
		{"only spaces", "   ", "", 80, false},
		{"NUL", "a\x00b", "a\x00b", 80, false},
		{"newline inside", "a\nb", "a\nb", 80, false},
		{"escape", "a\x1bb", "a\x1bb", 80, false},
		{"right-to-left override", "a\u202eb", "a\u202eb", 80, false},
		{"left-to-right embedding", "a\u202ab", "a\u202ab", 80, false},
		{"first strong isolate", "a\u2068b", "a\u2068b", 80, false},
		{"pop directional isolate", "a\u2069b", "a\u2069b", 80, false},
		{"not UTF-8", "a\xffb", "a\xffb", 80, false},
		{"emoji", "👍 yes", "👍 yes", 80, true},
		// Review, finding 8: invisible format characters (Unicode category Cf).
		{"zero-width space", "Yes\u200b", "Yes\u200b", 80, false},
		{"byte order mark", "\ufeffYes", "\ufeffYes", 80, false},
		{"left-to-right mark", "a\u200eb", "a\u200eb", 80, false},
		{"Arabic letter mark", "a\u061cb", "a\u061cb", 80, false},
		{"zero-width joiner in an emoji", "\U0001F469\u200d\U0001F4BB", "\U0001F469\u200d\U0001F4BB", 80, true},
		{"soft hyphen, as Word pastes it", "pre\u00addavanje", "pre\u00addavanje", 80, true},
		{"nothing visible", "\u200d", "\u200d", 80, false},
		{"only a soft hyphen", "\u00ad", "\u00ad", 80, false},
	}
	for _, tt := range tests {
		got, ok := CleanText(tt.in, tt.max)
		if got != tt.want || ok != tt.ok {
			t.Errorf("%s: CleanText(%q, %d) = %q, %v; want %q, %v", tt.name, tt.in, tt.max, got, ok, tt.want, tt.ok)
		}
	}
}
