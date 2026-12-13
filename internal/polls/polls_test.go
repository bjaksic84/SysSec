package polls

import (
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func form(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	return v
}

// valid is a single-choice form with two options and four empty fields, as
// the editor posts it.
func valid(extra ...string) url.Values {
	v := form("question", " Which law? ", "kind", "single", "max_choices", "3", "results_visibility", "live",
		"option", " Newton ", "option", "", "option", "Hooke", "option", "  ", "option", "", "option", "")
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return v
}

// Plan S2a, check 2: a valid form gives the draft, trimmed, with empty
// option fields skipped and single choice fixed at one.
func TestParseDraftValid(t *testing.T) {
	t.Parallel()
	d, msg := ParseDraft(valid())
	want := Draft{Question: "Which law?", Kind: KindSingle, MaxChoices: 1, Visibility: VisibilityLive, Options: []string{"Newton", "Hooke"}}
	if msg != "" || !reflect.DeepEqual(d, want) {
		t.Errorf("ParseDraft() = %+v, %q; want %+v", d, msg, want)
	}

	multi := form("question", "Which units?", "kind", "multi", "max_choices", "3", "results_visibility", "after_close",
		"option", "J", "option", "W", "option", "N")
	d, msg = ParseDraft(multi)
	want = Draft{Question: "Which units?", Kind: KindMulti, MaxChoices: 3, Visibility: VisibilityAfterClose, Options: []string{"J", "W", "N"}}
	if msg != "" || !reflect.DeepEqual(d, want) {
		t.Errorf("ParseDraft(multi) = %+v, %q; want %+v", d, msg, want)
	}

	ten := form("question", "q", "kind", "multi", "max_choices", "10", "results_visibility", "hidden")
	for i := range 10 {
		ten.Add("option", strings.Repeat("o", i+1))
	}
	if d, msg := ParseDraft(ten); msg != "" || len(d.Options) != 10 || d.MaxChoices != 10 {
		t.Errorf("ParseDraft(10 options, 10 choices) = %+v, %q", d, msg)
	}
}

// Plan S2a, check 2: each invalid field is refused with its message, and the
// draft keeps what was typed, so the form can be shown again.
func TestParseDraftInvalid(t *testing.T) {
	t.Parallel()
	eleven := valid()
	eleven.Del("option")
	for i := range 11 {
		eleven.Add("option", strings.Repeat("o", i+1))
	}
	tests := []struct {
		name string
		form url.Values
		want string
	}{
		{"no question", valid("question", "  "), MsgQuestion},
		{"question of 201 characters", valid("question", strings.Repeat("q", 201)), MsgQuestion},
		{"question with a control character", valid("question", "a\x1bb"), MsgQuestion},
		{"question with a bidi override", valid("question", "a\u202eb"), MsgQuestion},
		{"unknown kind", valid("kind", "ranked"), MsgKind},
		{"no kind", valid("kind", ""), MsgKind},
		{"unknown visibility", valid("results_visibility", "public"), MsgVisibility},
		{"one option", form("question", "q", "kind", "single", "results_visibility", "live", "option", "A", "option", ""), MsgOptionCount},
		{"eleven options", eleven, MsgOptionCount},
		{"label of 81 characters", valid("option", strings.Repeat("l", 81)), MsgLabel},
		{"label with a NUL", form("question", "q", "kind", "single", "results_visibility", "live", "option", "A", "option", "B\x00"), MsgLabel},
		{"the same label twice", form("question", "q", "kind", "single", "results_visibility", "live", "option", "A", "option", " A "), MsgDuplicate},
		{"multi with 1 choice", valid("kind", "multi", "max_choices", "1"), MsgMaxChoices},
		{"multi with more choices than options", valid("kind", "multi", "max_choices", "3"), MsgMaxChoices},
		{"multi with no number", valid("kind", "multi", "max_choices", "two"), MsgMaxChoices},
	}
	for _, tt := range tests {
		d, msg := ParseDraft(tt.form)
		if msg != tt.want {
			t.Errorf("%s: message %q, want %q", tt.name, msg, tt.want)
		}
		if q := strings.TrimSpace(tt.form.Get("question")); d.Question != q {
			t.Errorf("%s: the draft lost the typed question: %q", tt.name, d.Question)
		}
	}
}
