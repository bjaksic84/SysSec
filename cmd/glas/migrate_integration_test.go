//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/bjaksic84/glas/internal/testenv"
	"github.com/bjaksic84/glas/migrations"
)

// Plan S1a, check 1, through the command: up applies three migrations, a
// second up applies none, and status lists all three as applied.
func TestMigrateCommand(t *testing.T) {
	t.Parallel()
	dbURL := testenv.DatabaseURL(t)
	secrets := []string{password(t, dbURL)}
	env := envMap(map[string]string{"GLAS_DATABASE_URL": dbURL})
	migrate := func(action string) string {
		t.Helper()
		args := []string{"migrate"}
		if action != "" {
			args = append(args, action)
		}
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr, env); code != exitOK {
			t.Fatalf("glas migrate %s: exit %d\nstdout: %s\nstderr: %s",
				action, code, redact(stdout.String(), secrets), redact(stderr.String(), secrets))
		}
		if out := stdout.String() + stderr.String(); redact(out, secrets) != out {
			t.Errorf("glas migrate %s: output contains the password:\n%s", action, redact(out, secrets))
		}
		return stdout.String()
	}

	want, err := fs.Glob(migrations.FS, "*.sql") // every embedded migration, in order
	if err != nil || len(want) == 0 {
		t.Fatalf("embedded migrations: %v, %v", want, err)
	}
	if got := applied(t, migrate("up")); got != len(want) {
		t.Errorf("first glas migrate up applied %d migrations, want %d", got, len(want))
	}
	if got := applied(t, migrate("")); got != 0 { // bare glas migrate means up
		t.Errorf("second run applied %d migrations, want 0", got)
	}
	status := migrate("status")
	for _, name := range want {
		if !regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\dT\S+\s+` + regexp.QuoteMeta(name) + `$`).MatchString(status) {
			t.Errorf("status doesn't list %s as applied:\n%s", name, redact(status, secrets))
		}
	}
}

// applied reads the count from the "migrations up to date" log line.
func applied(t *testing.T, out string) int {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		var rec struct {
			Msg     string `json:"msg"`
			Applied *int   `json:"applied"`
		}
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Msg == "migrations up to date" && rec.Applied != nil {
			return *rec.Applied
		}
	}
	t.Fatalf("no \"migrations up to date\" line in:\n%s", out)
	return 0
}
