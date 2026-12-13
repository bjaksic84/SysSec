package main

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	"github.com/bjaksic84/glas/internal/version"
)

func noEnv(string) (string, bool) { return "", false }

func TestRunVersion(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr, noEnv); code != 0 {
		t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
	}
	for _, want := range []string{"glas " + version.Version, "commit", "built", runtime.Version(), version.Accent} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output does not contain %q:\n%s", want, stdout.String())
		}
	}
}

func TestRunUsage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{"no command", nil, 2, "", "Usage: glas"},
		{"unknown command", []string{"frobnicate"}, 2, "", `unknown command "frobnicate"`},
		{"version takes no arguments", []string{"version", "--json"}, 2, "", "takes no arguments"},
		// Docker reserves exit code 2 for HEALTHCHECK, so healthcheck exits 0 or 1 only.
		{"healthcheck takes no arguments", []string{"healthcheck", "now"}, 1, "", "takes no arguments"},
		{"help", []string{"help"}, 0, "Usage: glas", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := run(tt.args, &stdout, &stderr, noEnv)
			if code != tt.wantCode {
				t.Errorf("exit code %d, want %d", code, tt.wantCode)
			}
			if !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("stdout does not contain %q:\n%s", tt.wantStdout, stdout.String())
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr does not contain %q:\n%s", tt.wantStderr, stderr.String())
			}
		})
	}
}
