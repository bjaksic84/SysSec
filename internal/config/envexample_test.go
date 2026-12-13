package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// An assignment, commented out or not: "GLAS_ADDR=:8080" or "# GLAS_X_FILE=/path".
var envLine = regexp.MustCompile(`^#?\s*(GLAS_[A-Z0-9_]+)=(.*)$`)

// TestEnvExampleMatchesVars keeps .env.example and the variable table in step
// (spec section 9): the same names, the _FILE form of every secret, and the
// same defaults.
func TestEnvExampleMatchesVars(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	inFile := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		m := envLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		if _, dup := inFile[m[1]]; dup {
			t.Errorf(".env.example:%d: %s appears twice", i+1, m[1])
		}
		inFile[m[1]] = m[2]
	}

	want := map[string]bool{}
	for _, v := range vars {
		want[v.Name] = true
		if v.Secret {
			want[v.Name+"_FILE"] = true
		}
	}
	for name := range want {
		if _, ok := inFile[name]; !ok {
			t.Errorf(".env.example does not list %s", name)
		}
	}
	for name := range inFile {
		if !want[name] {
			t.Errorf(".env.example lists %s, which internal/config does not read", name)
		}
	}
	for _, v := range vars {
		if got, ok := inFile[v.Name]; ok && v.Default != "" && got != v.Default {
			t.Errorf(".env.example: %s=%s, but the default in internal/config is %s", v.Name, got, v.Default)
		}
	}
}
