package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Values that must never appear in an error message or printed output.
const (
	dbPassword = "db-pw-7f3a9c"
	kvPassword = "kv-pw-2b8e1d"
)

func testKey(b byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

func validEnv() map[string]string {
	return map[string]string{
		"GLAS_PUBLIC_URL":   "https://glas.example.org",
		"GLAS_DATABASE_URL": "postgres://glas:" + dbPassword + "@db:5432/glas",
		"GLAS_REDIS_URL":    "redis://:" + kvPassword + "@kv:6379/0",
		"GLAS_SECRET_KEYS":  testKey(1),
	}
}

func lookupMap(m map[string]string) LookupFunc {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

// load runs the loader with a fixed OS host name, so results don't depend on
// the machine.
func load(t *testing.T, env map[string]string) (*Config, *loader, error) {
	t.Helper()
	l := newLoader(lookupMap(env))
	l.osHostname = func() (string, error) { return "test-host", nil }
	cfg := l.load()
	return cfg, l, l.err()
}

func problemsOf(t *testing.T, err error) []Problem {
	t.Helper()
	var cerr *Error
	if !errors.As(err, &cerr) {
		t.Fatalf("error = %v, want *config.Error", err)
	}
	return cerr.Problems
}

func TestLoadDefaults(t *testing.T) {
	t.Parallel()
	cfg, _, err := load(t, validEnv())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"PublicURL", cfg.PublicURL.String(), "https://glas.example.org"},
		{"DatabaseURL", cfg.DatabaseURL.Reveal(), validEnv()["GLAS_DATABASE_URL"]},
		{"RedisURL", cfg.RedisURL.Reveal(), validEnv()["GLAS_REDIS_URL"]},
		{"SecretKeys", len(cfg.SecretKeys), 1},
		{"Addr", cfg.Addr, ":8080"},
		{"OpsAddr", cfg.OpsAddr, ":8081"},
		{"DBMaxConns", cfg.DBMaxConns, 10},
		{"RedisPrefix", cfg.RedisPrefix, "glas:"},
		{"TrustedProxies", fmt.Sprint(cfg.TrustedProxies), "[127.0.0.1/32 ::1/128]"},
		{"Hostname", cfg.Hostname, "test-host"},
		{"LogLevel", cfg.LogLevel, slog.LevelInfo},
		{"LogFormat", cfg.LogFormat, "json"},
		{"SessionTTL", cfg.SessionTTL, 12 * time.Hour},
		{"DrainDelay", cfg.DrainDelay, 5 * time.Second},
		{"ShutdownTimeout", cfg.ShutdownTimeout, 20 * time.Second},
		{"AdminPasswordFile", cfg.AdminPasswordFile, ""},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if len(cfg.SecretKeys) == 1 && len(cfg.SecretKeys[0]) != 32 {
		t.Errorf("SecretKeys[0] is %d bytes, want 32", len(cfg.SecretKeys[0]))
	}
}

func TestLoadMissingRequiredListsEveryProblem(t *testing.T) {
	t.Parallel()
	_, err := Load(lookupMap(nil))
	if err == nil {
		t.Fatal("Load with an empty environment succeeded")
	}
	var got []string
	for _, p := range problemsOf(t, err) {
		got = append(got, p.Var)
	}
	want := []string{"GLAS_PUBLIC_URL", "GLAS_DATABASE_URL", "GLAS_REDIS_URL", "GLAS_SECRET_KEYS"}
	if !slices.Equal(got, want) {
		t.Errorf("problems for %v, want %v in that order", got, want)
	}
	msg := err.Error()
	t.Logf("error message:\n%s", msg)
	for _, name := range want {
		if !strings.Contains(msg, name) {
			t.Errorf("error message does not name %s:\n%s", name, msg)
		}
	}
	if !strings.Contains(msg, "GLAS_DATABASE_URL_FILE") {
		t.Errorf("error message does not mention the _FILE form of a secret:\n%s", msg)
	}
}

func TestLoadReportsProblemsInTableOrder(t *testing.T) {
	t.Parallel()
	env := validEnv()
	env["GLAS_SHUTDOWN_TIMEOUT"] = "0s"
	env["GLAS_LOG_FORMAT"] = "xml"
	env["GLAS_ADDR"] = "nope"
	delete(env, "GLAS_PUBLIC_URL")
	_, _, err := load(t, env)
	var got []string
	for _, p := range problemsOf(t, err) {
		got = append(got, p.Var)
	}
	want := []string{"GLAS_PUBLIC_URL", "GLAS_ADDR", "GLAS_LOG_FORMAT", "GLAS_SHUTDOWN_TIMEOUT"}
	if !slices.Equal(got, want) {
		t.Errorf("problems for %v, want %v", got, want)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		set     map[string]string
		wantVar string
		wantMsg string
	}{
		{"public URL scheme", map[string]string{"GLAS_PUBLIC_URL": "ftp://glas.example.org"}, "GLAS_PUBLIC_URL", "http:// or https://"},
		{"public URL without host", map[string]string{"GLAS_PUBLIC_URL": "https://"}, "GLAS_PUBLIC_URL", "host"},
		{"public URL with only a port", map[string]string{"GLAS_PUBLIC_URL": "https://:443"}, "GLAS_PUBLIC_URL", "host"},
		{"public URL with credentials", map[string]string{"GLAS_PUBLIC_URL": "https://u:p@glas.example.org"}, "GLAS_PUBLIC_URL", "user name"},
		{"public URL with a path", map[string]string{"GLAS_PUBLIC_URL": "https://glas.example.org/glas"}, "GLAS_PUBLIC_URL", "path"},
		{"database URL scheme", map[string]string{"GLAS_DATABASE_URL": "mysql://glas:" + dbPassword + "@db/glas"}, "GLAS_DATABASE_URL", "postgres://"},
		{"database URL unparsable", map[string]string{"GLAS_DATABASE_URL": "postgres://glas:" + dbPassword + "@db:port/glas"}, "GLAS_DATABASE_URL", "not a valid URL"},
		{"redis URL scheme", map[string]string{"GLAS_REDIS_URL": "http://:" + kvPassword + "@kv:6379"}, "GLAS_REDIS_URL", "redis://"},
		{"secret key too short", map[string]string{"GLAS_SECRET_KEYS": base64.StdEncoding.EncodeToString([]byte("short"))}, "GLAS_SECRET_KEYS", "key 1 is 5 bytes"},
		{"secret key not base64", map[string]string{"GLAS_SECRET_KEYS": testKey(1) + ",not*base64"}, "GLAS_SECRET_KEYS", "key 2 is not standard base64"},
		{"secret key list with an empty entry", map[string]string{"GLAS_SECRET_KEYS": testKey(1) + ","}, "GLAS_SECRET_KEYS", "key 2 is empty"},
		{"address without port", map[string]string{"GLAS_ADDR": "8080"}, "GLAS_ADDR", "host:port"},
		{"address with port 0", map[string]string{"GLAS_ADDR": ":0"}, "GLAS_ADDR", "1 to 65535"},
		{"address with a named port", map[string]string{"GLAS_OPS_ADDR": ":http"}, "GLAS_OPS_ADDR", "1 to 65535"},
		{"ops port same as app port", map[string]string{"GLAS_ADDR": ":9000", "GLAS_OPS_ADDR": "127.0.0.1:9000"}, "GLAS_OPS_ADDR", "different port"},
		{"pool size zero", map[string]string{"GLAS_DB_MAX_CONNS": "0"}, "GLAS_DB_MAX_CONNS", "at least 1"},
		{"pool size not a number", map[string]string{"GLAS_DB_MAX_CONNS": "ten"}, "GLAS_DB_MAX_CONNS", "at least 1"},
		{"trusted proxy without prefix length", map[string]string{"GLAS_TRUSTED_PROXIES": "10.0.0.1"}, "GLAS_TRUSTED_PROXIES", "CIDR"},
		{"host name with a space", map[string]string{"GLAS_HOSTNAME": "glas 1"}, "GLAS_HOSTNAME", "letters, digits"},
		{"log level", map[string]string{"GLAS_LOG_LEVEL": "verbose"}, "GLAS_LOG_LEVEL", "debug, info, warn or error"},
		{"log format", map[string]string{"GLAS_LOG_FORMAT": "xml"}, "GLAS_LOG_FORMAT", "json or text"},
		{"duration without unit", map[string]string{"GLAS_SESSION_TTL": "12"}, "GLAS_SESSION_TTL", "duration"},
		{"duration zero", map[string]string{"GLAS_SESSION_TTL": "0s"}, "GLAS_SESSION_TTL", "more than 0"},
		{"negative drain delay", map[string]string{"GLAS_DRAIN_DELAY": "-1s"}, "GLAS_DRAIN_DELAY", "at least 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := validEnv()
			for k, v := range tt.set {
				env[k] = v
			}
			_, _, err := load(t, env)
			problems := problemsOf(t, err)
			if len(problems) != 1 {
				t.Fatalf("got %d problems, want 1: %v", len(problems), err)
			}
			if p := problems[0]; p.Var != tt.wantVar || !strings.Contains(p.Message, tt.wantMsg) {
				t.Errorf("problem = %s: %q, want %s containing %q", p.Var, p.Message, tt.wantVar, tt.wantMsg)
			}
			for _, secret := range []string{dbPassword, kvPassword} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error message contains a secret value:\n%s", err)
				}
			}
		})
	}
}

func TestLoadAcceptsValidValues(t *testing.T) {
	t.Parallel()
	env := validEnv()
	env["GLAS_PUBLIC_URL"] = "http://localhost:8080/"
	env["GLAS_SECRET_KEYS"] = testKey(2) + ", " + testKey(1)
	env["GLAS_TRUSTED_PROXIES"] = "10.0.0.0/8, fd00::/8"
	env["GLAS_HOSTNAME"] = "glas-7d9f8c-x2x4q"
	env["GLAS_LOG_LEVEL"] = "DEBUG"
	env["GLAS_DRAIN_DELAY"] = "0"
	env["GLAS_DATABASE_URL"] = "postgresql://glas@/glas?host=/run/postgresql"
	env["GLAS_REDIS_URL"] = "rediss://kv:6380/1"
	cfg, _, err := load(t, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.SecretKeys) != 2 || cfg.SecretKeys[0][0] != 2 {
		t.Errorf("SecretKeys: want 2 keys with the first one first")
	}
	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	if !slices.Equal(cfg.TrustedProxies, want) {
		t.Errorf("TrustedProxies = %v, want %v", cfg.TrustedProxies, want)
	}
	if cfg.Hostname != "glas-7d9f8c-x2x4q" || cfg.LogLevel != slog.LevelDebug || cfg.DrainDelay != 0 {
		t.Errorf("Hostname, LogLevel, DrainDelay = %q, %v, %v", cfg.Hostname, cfg.LogLevel, cfg.DrainDelay)
	}
}

func TestLoadEmptyValueMeansUnset(t *testing.T) {
	t.Parallel()
	env := validEnv()
	env["GLAS_ADDR"] = ""
	env["GLAS_PUBLIC_URL"] = ""
	cfg, _, err := load(t, env)
	problems := problemsOf(t, err)
	if len(problems) != 1 || problems[0].Var != "GLAS_PUBLIC_URL" {
		t.Fatalf("problems = %v, want only GLAS_PUBLIC_URL", problems)
	}
	if cfg.Addr != ":8080" {
		t.Errorf("Addr = %q, want the default :8080", cfg.Addr)
	}
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadSecretsFromFiles(t *testing.T) {
	t.Parallel()
	env := validEnv()
	values := map[string]string{
		"GLAS_DATABASE_URL": env["GLAS_DATABASE_URL"],
		"GLAS_REDIS_URL":    env["GLAS_REDIS_URL"],
		"GLAS_SECRET_KEYS":  testKey(3) + "," + testKey(4),
	}
	for name, value := range values {
		delete(env, name)
		env[name+"_FILE"] = writeFile(t, value+"\n")
	}
	cfg, _, err := load(t, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DatabaseURL.Reveal() != values["GLAS_DATABASE_URL"] {
		t.Error("DatabaseURL from file does not match the file content")
	}
	if cfg.RedisURL.Reveal() != values["GLAS_REDIS_URL"] {
		t.Error("RedisURL from file does not match the file content")
	}
	if len(cfg.SecretKeys) != 2 || cfg.SecretKeys[0][0] != 3 {
		t.Error("SecretKeys from file: want 2 keys with the first one first")
	}
}

func TestLoadSecretFileProblems(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing")
	tests := []struct {
		name    string
		set     map[string]string
		unset   string
		wantVar string
		wantMsg string
	}{
		{"both forms set", map[string]string{"GLAS_REDIS_URL_FILE": writeFile(t, "redis://kv:6379")}, "", "GLAS_REDIS_URL", "not both"},
		{"file missing", map[string]string{"GLAS_REDIS_URL_FILE": missing}, "GLAS_REDIS_URL", "GLAS_REDIS_URL", "GLAS_REDIS_URL_FILE"},
		{"file empty", map[string]string{"GLAS_SECRET_KEYS_FILE": writeFile(t, "\n")}, "GLAS_SECRET_KEYS", "GLAS_SECRET_KEYS", "is empty"},
		{"_FILE on a variable that is not secret", map[string]string{"GLAS_ADDR_FILE": writeFile(t, ":8080")}, "", "GLAS_ADDR", "not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := validEnv()
			delete(env, tt.unset)
			for k, v := range tt.set {
				env[k] = v
			}
			_, _, err := load(t, env)
			problems := problemsOf(t, err)
			if len(problems) != 1 {
				t.Fatalf("got %d problems, want 1: %v", len(problems), err)
			}
			if p := problems[0]; p.Var != tt.wantVar || !strings.Contains(p.Message, tt.wantMsg) {
				t.Errorf("problem = %s: %q, want %s containing %q", p.Var, p.Message, tt.wantVar, tt.wantMsg)
			}
		})
	}
}

func TestSecretsNeverPrinted(t *testing.T) {
	t.Parallel()
	env := validEnv()
	key := base64.StdEncoding.EncodeToString([]byte("glas-test-secret-key-0123456789!"))
	env["GLAS_SECRET_KEYS"] = key
	cfg, _, err := load(t, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var out bytes.Buffer
	// fmt calls String only for %v, %s, %x, %X and %q; the other verbs print
	// the underlying value unless the type is a fmt.Formatter.
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%b", "%o", "%c", "%U", "%t"} {
		fmt.Fprintf(&out, verb+"\n", cfg)
		fmt.Fprintf(&out, verb+"\n", *cfg)
	}
	js, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	out.Write(js)
	slog.New(slog.NewJSONHandler(&out, nil)).Info("cfg", "cfg", cfg, "db", cfg.DatabaseURL, "keys", cfg.SecretKeys)
	slog.New(slog.NewTextHandler(&out, nil)).Info("cfg", "cfg", cfg, "db", cfg.DatabaseURL, "keys", cfg.SecretKeys)

	rawKey, _ := base64.StdEncoding.DecodeString(key)
	for _, secret := range []string{dbPassword, kvPassword, key, string(rawKey), fmt.Sprintf("%x", rawKey)} {
		if strings.Contains(out.String(), secret) {
			t.Fatalf("printed output contains a secret value:\n%s", out.String())
		}
	}
	if !strings.Contains(out.String(), "[redacted]") {
		t.Errorf("printed output does not show [redacted]:\n%s", out.String())
	}
}

func TestEveryVariableIsRead(t *testing.T) {
	t.Parallel()
	_, l, err := load(t, validEnv())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, v := range vars {
		if !l.used[v.Name] {
			t.Errorf("%s is in the variable table but Load never reads it", v.Name)
		}
	}
}

func TestHostnameFallsBackToOS(t *testing.T) {
	t.Parallel()
	l := newLoader(lookupMap(validEnv()))
	l.osHostname = func() (string, error) { return "", errors.New("no host name") }
	l.load()
	problems := problemsOf(t, l.err())
	if len(problems) != 1 || problems[0].Var != "GLAS_HOSTNAME" {
		t.Errorf("problems = %v, want one for GLAS_HOSTNAME", problems)
	}
}

func TestOpsAddrReadsNothingElse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		env     map[string]string
		want    string
		wantErr bool
	}{
		{"default", nil, ":8081", false},
		{"set", map[string]string{"GLAS_OPS_ADDR": "127.0.0.1:9091"}, "127.0.0.1:9091", false},
		{"invalid", map[string]string{"GLAS_OPS_ADDR": "9091"}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var asked []string
			lookup := func(k string) (string, bool) {
				asked = append(asked, k)
				v, ok := tt.env[k]
				return v, ok
			}
			got, err := OpsAddr(lookup)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("OpsAddr() = %q, %v; want %q, error %v", got, err, tt.want, tt.wantErr)
			}
			for _, k := range asked {
				if k != "GLAS_OPS_ADDR" && k != "GLAS_OPS_ADDR_FILE" {
					t.Errorf("OpsAddr read %s", k)
				}
			}
		})
	}
}

// glas migrate reads the database URL and the logging settings, nothing else,
// so a migration never fails because of an unrelated variable (D-039).
func TestLoadMigrateReadsOnlyWhatItNeeds(t *testing.T) {
	t.Parallel()
	allowed := map[string]bool{
		"GLAS_DATABASE_URL": true, "GLAS_DATABASE_URL_FILE": true,
		"GLAS_HOSTNAME": true, "GLAS_HOSTNAME_FILE": true,
		"GLAS_LOG_LEVEL": true, "GLAS_LOG_LEVEL_FILE": true,
		"GLAS_LOG_FORMAT": true, "GLAS_LOG_FORMAT_FILE": true,
	}
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string // "" means no error
	}{
		{"database URL only", map[string]string{"GLAS_DATABASE_URL": "postgres://glas@db/glas"}, ""},
		{"unrelated variables broken", map[string]string{
			"GLAS_DATABASE_URL": "postgres://glas@db/glas", "GLAS_SECRET_KEYS": "short", "GLAS_PUBLIC_URL": "nope",
		}, ""},
		{"missing database URL", map[string]string{"GLAS_PUBLIC_URL": "http://localhost:8080"}, "GLAS_DATABASE_URL: required"},
		{"wrong scheme", map[string]string{"GLAS_DATABASE_URL": "mysql://db/glas"}, "GLAS_DATABASE_URL: must start with"},
		{"bad log level", map[string]string{"GLAS_DATABASE_URL": "postgres://db/glas", "GLAS_LOG_LEVEL": "loud"}, "GLAS_LOG_LEVEL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var asked []string
			lookup := func(k string) (string, bool) {
				asked = append(asked, k)
				v, ok := tt.env[k]
				return v, ok
			}
			cfg, err := LoadMigrate(lookup)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("LoadMigrate() error = %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("LoadMigrate() error = %v, want one containing %q", err, tt.wantErr)
			case tt.wantErr == "":
				if cfg.DatabaseURL.Reveal() != tt.env["GLAS_DATABASE_URL"] || cfg.LogFormat != "json" || cfg.Hostname == "" {
					t.Errorf("LoadMigrate() = %+v", cfg)
				}
			}
			for _, k := range asked {
				if !allowed[k] {
					t.Errorf("LoadMigrate read %s", k)
				}
			}
		})
	}
}

// glas admin reads the database URL, the admin password file and the logging
// settings, nothing else (D-054).
func TestLoadAdminReadsOnlyWhatItNeeds(t *testing.T) {
	t.Parallel()
	allowed := map[string]bool{
		"GLAS_DATABASE_URL": true, "GLAS_DATABASE_URL_FILE": true,
		"GLAS_ADMIN_PASSWORD_FILE": true, "GLAS_ADMIN_PASSWORD_FILE_FILE": true,
		"GLAS_HOSTNAME": true, "GLAS_HOSTNAME_FILE": true,
		"GLAS_LOG_LEVEL": true, "GLAS_LOG_LEVEL_FILE": true,
		"GLAS_LOG_FORMAT": true, "GLAS_LOG_FORMAT_FILE": true,
	}
	var asked []string
	lookup := func(k string) (string, bool) {
		asked = append(asked, k)
		v, ok := map[string]string{
			"GLAS_DATABASE_URL":        "postgres://glas@db/glas",
			"GLAS_ADMIN_PASSWORD_FILE": "/run/secrets/admin_password",
			"GLAS_SECRET_KEYS":         "short", // broken, and not read
		}[k]
		return v, ok
	}
	cfg, err := LoadAdmin(lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseURL.Reveal() != "postgres://glas@db/glas" || cfg.PasswordFile != "/run/secrets/admin_password" || cfg.LogFormat != "json" {
		t.Errorf("LoadAdmin() = %+v", cfg)
	}
	for _, k := range asked {
		if !allowed[k] {
			t.Errorf("LoadAdmin read %s", k)
		}
	}
	if _, err := LoadAdmin(func(string) (string, bool) { return "", false }); err == nil ||
		!strings.Contains(err.Error(), "GLAS_DATABASE_URL: required") {
		t.Errorf("LoadAdmin() without a database URL = %v", err)
	}
}
