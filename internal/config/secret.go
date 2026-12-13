package config

import (
	"fmt"
	"io"
	"log/slog"
)

const redacted = "[redacted]"

// Secret is a configuration value that must stay out of logs and errors.
// fmt (every verb), log/slog and encoding/json all print it as [redacted];
// only Reveal returns the value.
type Secret string

// Reveal returns the secret value. Pass it straight to the client that needs
// it, never to a log line or an error.
func (s Secret) Reveal() string { return string(s) }

// Format makes every fmt verb print [redacted]. String alone isn't enough:
// fmt calls it only for %v, %s, %x, %X and %q, and %d would print the value.
func (Secret) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, redacted) }
func (Secret) String() string               { return redacted }
func (Secret) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// SecretKeys holds the decoded GLAS_SECRET_KEYS. The first key signs and
// every key verifies, so keys rotate without logging anyone out. It prints as
// [redacted], like Secret; a single key taken out of it is a plain []byte.
type SecretKeys [][]byte

func (SecretKeys) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, redacted) }
func (SecretKeys) String() string               { return redacted }
func (SecretKeys) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (SecretKeys) MarshalText() ([]byte, error) { return []byte(redacted), nil }
