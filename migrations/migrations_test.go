package migrations_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/bjaksic84/glas/migrations"
)

var fileName = regexp.MustCompile(`^(\d{5})_[a-z0-9_]+\.sql$`)

// sqlFiles returns the embedded migration file names, in order.
func sqlFiles(t *testing.T) []string {
	t.Helper()
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no migrations embedded")
	}
	return names
}

// Files are numbered 00001, 00002, … without gaps, and every one is a
// forward-only goose migration (D-039): glas migrate has no down.
func TestMigrationFiles(t *testing.T) {
	t.Parallel()
	for i, name := range sqlFiles(t) {
		m := fileName.FindStringSubmatch(name)
		if m == nil {
			t.Errorf("%s: name must look like 00001_create_things.sql", name)
			continue
		}
		if n, _ := strconv.Atoi(m[1]); n != i+1 {
			t.Errorf("%s: version %d, want %d (no gaps, no duplicates)", name, n, i+1)
		}
		body, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "-- +goose Up") {
			t.Errorf("%s: no -- +goose Up annotation", name)
		}
		if strings.Contains(string(body), "-- +goose Down") {
			t.Errorf("%s: has a -- +goose Down section; migrations are forward only (D-039)", name)
		}
	}
}

// A migration that has been merged is never edited (spec section 5, CLAUDE.md):
// a rolling update runs two app versions against one schema, and a database
// that already applied the old text never sees the new one. SHA256SUMS holds
// the hash of every migration, so an edit fails here.
func TestAppliedMigrationsNeverChange(t *testing.T) {
	t.Parallel()
	sums := readSums(t)
	for _, name := range sqlFiles(t) {
		body, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		got := hex.EncodeToString(sum[:])
		want, ok := sums[name]
		switch {
		case !ok:
			t.Errorf("%s has no line in migrations/SHA256SUMS; add one with: shasum -a 256 migrations/%s", name, name)
		case got != want:
			t.Errorf("%s changed (sha256 %s, SHA256SUMS has %s). A merged migration is never edited; "+
				"write a new one instead. Only a migration that isn't on main yet may change, with its line", name, got, want)
		}
		delete(sums, name)
	}
	for name := range sums {
		t.Errorf("migrations/SHA256SUMS lists %s, which doesn't exist; a merged migration is never deleted", name)
	}
}

// readSums parses SHA256SUMS in the format shasum -a 256 writes:
// "<64 hex digits>  <path>", with the path relative to the repo root.
func readSums(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open("SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	line := regexp.MustCompile(`^([0-9a-f]{64})  migrations/(\S+)$`)
	sums := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		m := line.FindStringSubmatch(sc.Text())
		if m == nil {
			t.Errorf("SHA256SUMS:%d: want \"<sha256>  migrations/<file>\", got %q", n, sc.Text())
			continue
		}
		sums[m[2]] = m[1]
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return sums
}
