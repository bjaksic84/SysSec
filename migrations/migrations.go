// Package migrations holds Glas's schema migrations: goose SQL files,
// embedded in the binary and applied by glas migrate (spec section 5).
//
// Migrations expand, then contract: two app versions share one schema during
// a rolling update or a blue/green switch, so a migration must keep the
// previous version working, and a drop or rename takes two releases. They are
// forward only (D-039), and a merged migration is never edited: SHA256SUMS
// holds every file's hash, and migrations_test.go checks it.
package migrations

import "embed"

// FS holds every migration file, at its root.
//
//go:embed *.sql
var FS embed.FS
