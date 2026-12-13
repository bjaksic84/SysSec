package auth

import (
	"net/mail"
	"strings"
	"unicode/utf8"
)

// MaxDisplayName is the longest display name users.display_name takes.
const MaxDisplayName = 80

// ValidEmail reports whether s is a plain address such as ana@example.org,
// at most 254 characters: no display name, no angle brackets. glas admin and
// /admin/users share it.
func ValidEmail(s string) bool {
	a, err := mail.ParseAddress(s)
	return err == nil && a.Address == s && a.Name == "" && len(s) <= 254
}

// DefaultDisplayName is the part of the email before the @, at most
// MaxDisplayName characters.
func DefaultDisplayName(email string) string {
	local, _, _ := strings.Cut(email, "@")
	if r := []rune(local); len(r) > MaxDisplayName {
		return string(r[:MaxDisplayName])
	}
	return local
}

// ValidDisplayName reports whether name fits users.display_name.
func ValidDisplayName(name string) bool {
	n := utf8.RuneCountInString(name)
	return n >= 1 && n <= MaxDisplayName
}
