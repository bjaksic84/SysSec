package main

import (
	"bytes"
	"strings"
	"testing"
)

func envMap(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestMigrateArguments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{"down doesn't exist", []string{"migrate", "down"}, exitUsage, "Usage: glas migrate [up|status]"},
		{"one action at a time", []string{"migrate", "up", "status"}, exitUsage, "Usage: glas migrate [up|status]"},
		{"missing config names only the database URL", []string{"migrate"}, exitFail, "GLAS_DATABASE_URL: required"},
	}
	for _, tt := range tests {
		var stdout, stderr bytes.Buffer
		code := run(tt.args, &stdout, &stderr, noEnv)
		if code != tt.wantCode || !strings.Contains(stderr.String(), tt.wantStderr) {
			t.Errorf("%s: exit %d, stderr %q; want exit %d and %q", tt.name, code, stderr.String(), tt.wantCode, tt.wantStderr)
		}
		if strings.Contains(stderr.String(), "GLAS_PUBLIC_URL") {
			t.Errorf("%s: glas migrate complained about GLAS_PUBLIC_URL, which it doesn't need", tt.name)
		}
	}
}

// A database that doesn't answer fails the run with exit 1 and a JSON log
// line, and the password stays out of every line.
func TestMigrateUnreachableDatabase(t *testing.T) {
	t.Parallel()
	const password = "s3cret-Pa55-migrate"
	env := envMap(map[string]string{
		"GLAS_DATABASE_URL": "postgres://glas:" + password + "@127.0.0.1:1/glas?sslmode=disable",
		"GLAS_HOSTNAME":     "glas-migrate-test",
	})
	for _, action := range []string{"up", "status"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"migrate", action}, &stdout, &stderr, env); code != exitFail {
			t.Errorf("migrate %s: exit %d, want %d", action, code, exitFail)
		}
		out := stdout.String() + stderr.String()
		if strings.Contains(out, password) {
			t.Errorf("migrate %s: output contains the password:\n%s", action, out)
		}
		if !strings.Contains(stdout.String(), `"level":"ERROR"`) || !strings.Contains(stdout.String(), `"host":"glas-migrate-test"`) {
			t.Errorf("migrate %s: want a JSON error line with the host, got:\n%s", action, stdout.String())
		}
	}
}
