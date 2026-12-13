// Package polls holds the rules of a poll that don't need a request or a
// database: what the editor form may contain, and, in counts.go, the live
// counts in Valkey (spec sections 2 and 5).
package polls

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/bjaksic84/glas/internal/web"
)

// Kinds and results visibilities (spec section 2).
const (
	KindSingle = "single"
	KindMulti  = "multi"

	VisibilityLive       = "live"        // participants see counts while the poll is open
	VisibilityAfterClose = "after_close" // participants see the final counts
	VisibilityHidden     = "hidden"      // the lecturer only
)

// Limits from spec sections 2 and 5.
const (
	MaxQuestion = 200
	MaxLabel    = 80
	MinOptions  = 2
	MaxOptions  = 10
)

// The editor's messages, one per rule.
const (
	MsgQuestion    = "A question has 1 to 200 characters."
	MsgKind        = "Choose single or multiple choice."
	MsgVisibility  = "Choose who sees the results."
	MsgLabel       = "Each option has 1 to 80 characters."
	MsgOptionCount = "A poll has 2 to 10 options."
	MsgDuplicate   = "Two options have the same text."
	MsgMaxChoices  = "With multiple choice, students pick from 2 up to the number of options."
)

// Draft is a poll as the editor form gives it.
type Draft struct {
	Question   string
	Kind       string
	MaxChoices int // 1 for single choice
	Visibility string
	Options    []string // in order, without empty fields
}

// ParseDraft reads the editor form: question, kind, max_choices,
// results_visibility, and one option field per option, where empty fields are
// skipped. Text follows web.CleanText. It returns the draft, trimmed, and the
// first rule it breaks as a message, or "" when it breaks none. The draft
// keeps what was typed either way, so the form can be shown again.
func ParseDraft(form url.Values) (Draft, string) {
	question, questionOK := web.CleanText(form.Get("question"), MaxQuestion)
	d := Draft{Question: question, Kind: form.Get("kind"), Visibility: form.Get("results_visibility"), MaxChoices: 1}
	labelsOK := true
	for _, o := range form["option"] {
		if strings.TrimSpace(o) == "" {
			continue
		}
		label, ok := web.CleanText(o, MaxLabel)
		labelsOK = labelsOK && ok
		d.Options = append(d.Options, label)
	}
	if d.Kind == KindMulti {
		d.MaxChoices, _ = strconv.Atoi(form.Get("max_choices"))
	}
	switch {
	case !questionOK:
		return d, MsgQuestion
	case d.Kind != KindSingle && d.Kind != KindMulti:
		return d, MsgKind
	case d.Visibility != VisibilityLive && d.Visibility != VisibilityAfterClose && d.Visibility != VisibilityHidden:
		return d, MsgVisibility
	case !labelsOK:
		return d, MsgLabel
	case len(d.Options) < MinOptions || len(d.Options) > MaxOptions:
		return d, MsgOptionCount
	case hasDuplicate(d.Options):
		return d, MsgDuplicate
	case d.Kind == KindMulti && (d.MaxChoices < 2 || d.MaxChoices > len(d.Options)):
		return d, MsgMaxChoices
	}
	return d, ""
}

func hasDuplicate(labels []string) bool {
	sorted := slices.Clone(labels)
	slices.Sort(sorted)
	return len(slices.Compact(sorted)) != len(labels)
}
