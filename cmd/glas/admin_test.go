package main

import (
	"bytes"
	"strings"
	"testing"
)

// Spec section 6: the password comes from stdin or GLAS_ADMIN_PASSWORD_FILE,
// never from an argument. A password given as one is refused without being
// repeated, since terminals, CI logs and screen recordings keep output.
func TestAdminRefusesPasswordsInArguments(t *testing.T) {
	t.Parallel()
	const secret = "hunter2-correct-horse"
	env := envMap(map[string]string{"GLAS_DATABASE_URL": "postgres://glas@127.0.0.1:1/glas"})
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"positional argument", []string{"create-user", "--email", "a@example.org", "--role", "admin", secret}, "takes no arguments besides its flags"},
		{"password flag", []string{"create-user", "--email", "a@example.org", "--role", "admin", "--password=" + secret}, "-password"},
		{"password flag, separate value", []string{"create-user", "--password", secret, "--email", "a@example.org", "--role", "admin"}, "-password"},
	}
	for _, tt := range tests {
		var stdout, stderr bytes.Buffer
		code := runAdmin(tt.args, strings.NewReader(""), &stdout, &stderr, env)
		out := stdout.String() + stderr.String()
		if code != exitUsage || !strings.Contains(out, tt.want) {
			t.Errorf("%s: exit %d, output %q; want exit %d mentioning %q", tt.name, code, out, exitUsage, tt.want)
		}
		if strings.Contains(out, secret) {
			t.Errorf("%s: the output repeats the password", tt.name)
		}
	}
}

func TestAdminUsage(t *testing.T) {
	t.Parallel()
	env := envMap(map[string]string{"GLAS_DATABASE_URL": "postgres://glas@127.0.0.1:1/glas"})
	tests := []struct {
		name     string
		args     []string
		wantCode int
		want     string
	}{
		{"no command", nil, exitUsage, "Usage: glas admin"},
		{"unknown command", []string{"delete-everything"}, exitUsage, "Usage: glas admin"},
		{"missing email", []string{"create-user", "--role", "admin"}, exitUsage, "--email is required"},
		{"missing role", []string{"create-user", "--email", "a@example.org"}, exitUsage, "--role must be admin or lecturer"},
		{"unknown role", []string{"create-user", "--email", "a@example.org", "--role", "root"}, exitUsage, "--role must be admin or lecturer"},
		{"not an email", []string{"create-user", "--email", "ana", "--role", "admin"}, exitUsage, "--email"},
		{"a display name, not an address", []string{"create-user", "--email", "Ana <a@example.org>", "--role", "admin"}, exitUsage, "--email"},
		{"name too long", []string{"create-user", "--email", "a@example.org", "--role", "admin", "--name", strings.Repeat("n", 81)}, exitUsage, "--name"},
	}
	for _, tt := range tests {
		var stdout, stderr bytes.Buffer
		code := runAdmin(tt.args, strings.NewReader(""), &stdout, &stderr, env)
		if code != tt.wantCode || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%s: exit %d, stderr %q; want exit %d mentioning %q", tt.name, code, stderr.String(), tt.wantCode, tt.want)
		}
	}
}

// The password rules apply before anything touches the database.
func TestAdminChecksThePassword(t *testing.T) {
	t.Parallel()
	env := envMap(map[string]string{"GLAS_DATABASE_URL": "postgres://glas@127.0.0.1:1/glas"})
	for name, in := range map[string]string{
		"too short": "short\n",
		"too long":  strings.Repeat("p", 129) + "\n",
		"empty":     "",
	} {
		var stdout, stderr bytes.Buffer
		code := runAdmin([]string{"create-user", "--email", "a@example.org", "--role", "admin"}, strings.NewReader(in), &stdout, &stderr, env)
		if code != exitFail || !strings.Contains(stderr.String(), "password") {
			t.Errorf("%s: exit %d, stderr %q; want exit %d about the password", name, code, stderr.String(), exitFail)
		}
	}
}

func TestDefaultDisplayName(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"ana@example.org":                        "ana",
		"Ana.Novak@example.org":                  "Ana.Novak",
		strings.Repeat("x", 90) + "@example.org": strings.Repeat("x", 80),
	}
	for email, want := range tests {
		if got := defaultDisplayName(email); got != want {
			t.Errorf("defaultDisplayName(%q) = %q, want %q", email, got, want)
		}
	}
}

// Plan S1c, check 2: reset-password has create-user's input rules (spec
// section 6): never a password in an argument, and never repeated.
func TestResetPasswordInput(t *testing.T) {
	t.Parallel()
	const secret = "hunter2-correct-horse"
	env := envMap(map[string]string{"GLAS_DATABASE_URL": "postgres://glas@127.0.0.1:1/glas"})
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"positional argument", []string{"reset-password", "--email", "a@example.org", secret}, "takes no arguments besides its flags"},
		{"password flag", []string{"reset-password", "--email", "a@example.org", "--password=" + secret}, "-password"},
		{"password flag, separate value", []string{"reset-password", "--password", secret, "--email", "a@example.org"}, "-password"},
		{"missing email", []string{"reset-password"}, "--email is required"},
		{"not an email", []string{"reset-password", "--email", "ana"}, "--email"},
		{"a role", []string{"reset-password", "--email", "a@example.org", "--role", "admin"}, "-role"},
	}
	for _, tt := range tests {
		var stdout, stderr bytes.Buffer
		code := runAdmin(tt.args, strings.NewReader(""), &stdout, &stderr, env)
		out := stdout.String() + stderr.String()
		if code != exitUsage || !strings.Contains(out, tt.want) {
			t.Errorf("%s: exit %d, output %q; want exit %d mentioning %q", tt.name, code, out, exitUsage, tt.want)
		}
		if strings.Contains(out, secret) {
			t.Errorf("%s: the output repeats the password", tt.name)
		}
	}

	for name, in := range map[string]string{
		"too short": strings.Repeat("p", 14) + "\n",
		"too long":  strings.Repeat("p", 129) + "\n",
		"empty":     "",
	} {
		var stdout, stderr bytes.Buffer
		code := runAdmin([]string{"reset-password", "--email", "a@example.org"}, strings.NewReader(in), &stdout, &stderr, env)
		if code != exitFail || !strings.Contains(stderr.String(), "password") {
			t.Errorf("%s: exit %d, stderr %q; want exit %d about the password", name, code, stderr.String(), exitFail)
		}
	}

	var stdout, stderr bytes.Buffer
	runAdmin(nil, strings.NewReader(""), &stdout, &stderr, env)
	if !strings.Contains(stderr.String(), "reset-password --email E") {
		t.Errorf("glas admin's usage doesn't list reset-password:\n%s", stderr.String())
	}
}
