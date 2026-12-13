// Package config reads Glas's settings from environment variables (spec
// section 9). Load checks every variable before it fails, so one start of a
// misconfigured process lists everything that needs fixing.
package config

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config is the parsed configuration of one glas process.
type Config struct {
	PublicURL         *url.URL // external URL, for QR codes, secure cookies and the origin check
	DatabaseURL       Secret
	RedisURL          Secret
	SecretKeys        SecretKeys
	Addr              string // app listener
	OpsAddr           string // /livez, /readyz and /metrics; never routed by a proxy
	DBMaxConns        int
	RedisPrefix       string
	TrustedProxies    []netip.Prefix
	Hostname          string // shown in the footer and X-Glas-Host
	LogLevel          slog.Level
	LogFormat         string // "json" or "text"
	SessionTTL        time.Duration
	DrainDelay        time.Duration
	ShutdownTimeout   time.Duration
	AdminPasswordFile string // a path, read only by glas admin
}

// LookupFunc returns an environment variable and whether it is set, like
// os.LookupEnv.
type LookupFunc func(key string) (string, bool)

// variable describes one environment variable.
type variable struct {
	Name     string
	Default  string // used when the variable is unset or empty
	Required bool
	// Secret variables also accept Name+"_FILE", a path to a file holding the
	// value. Messages about a secret never include its value.
	Secret bool
}

// vars lists every variable Glas reads, in the order problems are reported.
// .env.example lists the same ones with the same defaults (envexample_test.go).
var vars = []variable{
	{Name: "GLAS_PUBLIC_URL", Required: true},
	{Name: "GLAS_DATABASE_URL", Required: true, Secret: true},
	{Name: "GLAS_REDIS_URL", Required: true, Secret: true},
	{Name: "GLAS_SECRET_KEYS", Required: true, Secret: true},
	{Name: "GLAS_ADDR", Default: ":8080"},
	{Name: "GLAS_OPS_ADDR", Default: ":8081"},
	{Name: "GLAS_DB_MAX_CONNS", Default: "10"},
	{Name: "GLAS_REDIS_PREFIX", Default: "glas:"},
	{Name: "GLAS_TRUSTED_PROXIES", Default: "127.0.0.1/32,::1/128"},
	{Name: "GLAS_HOSTNAME"}, // defaults to the OS host name
	{Name: "GLAS_LOG_LEVEL", Default: "info"},
	{Name: "GLAS_LOG_FORMAT", Default: "json"},
	{Name: "GLAS_SESSION_TTL", Default: "12h"},
	{Name: "GLAS_DRAIN_DELAY", Default: "5s"},
	{Name: "GLAS_SHUTDOWN_TIMEOUT", Default: "20s"},
	// Already a file path, so it has no _FILE form of its own.
	{Name: "GLAS_ADMIN_PASSWORD_FILE"},
}

const minKeyBytes = 32

// Load reads and checks the whole configuration. On failure it returns an
// *Error that lists every problem.
func Load(lookup LookupFunc) (*Config, error) {
	l := newLoader(lookup)
	cfg := l.load()
	if err := l.err(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// OpsAddr reads only GLAS_OPS_ADDR. glas healthcheck uses it so that a health
// check never reads a secret or fails because of an unrelated variable.
func OpsAddr(lookup LookupFunc) (string, error) {
	l := newLoader(lookup)
	addr := l.addr("GLAS_OPS_ADDR")
	if err := l.err(); err != nil {
		return "", err
	}
	return addr, nil
}

// Migrate is the configuration of glas migrate: the database URL, plus the
// settings every log line needs.
type Migrate struct {
	DatabaseURL Secret
	Hostname    string
	LogLevel    slog.Level
	LogFormat   string
}

// LoadMigrate reads only what glas migrate needs, so a migration never fails
// because of an unrelated variable (D-039). On failure it returns an *Error.
func LoadMigrate(lookup LookupFunc) (*Migrate, error) {
	l := newLoader(lookup)
	m := &Migrate{
		DatabaseURL: l.secretURL("GLAS_DATABASE_URL", "postgres", "postgresql"),
		Hostname:    l.hostname("GLAS_HOSTNAME"),
		LogLevel:    l.logLevel("GLAS_LOG_LEVEL"),
		LogFormat:   l.oneOf("GLAS_LOG_FORMAT", "json", "text"),
	}
	if err := l.err(); err != nil {
		return nil, err
	}
	return m, nil
}

// Admin is the configuration of glas admin.
type Admin struct {
	DatabaseURL  Secret
	PasswordFile string // GLAS_ADMIN_PASSWORD_FILE; empty means stdin
	Hostname     string
	LogLevel     slog.Level
	LogFormat    string
}

// LoadAdmin reads only what glas admin needs (D-054). On failure it returns
// an *Error.
func LoadAdmin(lookup LookupFunc) (*Admin, error) {
	l := newLoader(lookup)
	a := &Admin{
		DatabaseURL:  l.secretURL("GLAS_DATABASE_URL", "postgres", "postgresql"),
		PasswordFile: l.str("GLAS_ADMIN_PASSWORD_FILE"),
		Hostname:     l.hostname("GLAS_HOSTNAME"),
		LogLevel:     l.logLevel("GLAS_LOG_LEVEL"),
		LogFormat:    l.oneOf("GLAS_LOG_FORMAT", "json", "text"),
	}
	if err := l.err(); err != nil {
		return nil, err
	}
	return a, nil
}

// Problem is one missing or invalid variable.
type Problem struct {
	Var     string
	Message string
}

// Error lists every problem Load found, in the order of the variable table.
type Error struct {
	Problems []Problem
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("invalid configuration:")
	for _, p := range e.Problems {
		b.WriteString("\n  " + p.Var + ": " + p.Message)
	}
	return b.String()
}

type loader struct {
	lookup     LookupFunc
	osHostname func() (string, error)
	used       map[string]bool
	problems   []Problem
}

func newLoader(lookup LookupFunc) *loader {
	return &loader{lookup: lookup, osHostname: os.Hostname, used: map[string]bool{}}
}

func (l *loader) load() *Config {
	c := &Config{
		PublicURL:         l.publicURL("GLAS_PUBLIC_URL"),
		DatabaseURL:       l.secretURL("GLAS_DATABASE_URL", "postgres", "postgresql"),
		RedisURL:          l.secretURL("GLAS_REDIS_URL", "redis", "rediss"),
		SecretKeys:        l.secretKeys("GLAS_SECRET_KEYS"),
		Addr:              l.addr("GLAS_ADDR"),
		OpsAddr:           l.addr("GLAS_OPS_ADDR"),
		DBMaxConns:        l.positiveInt("GLAS_DB_MAX_CONNS"),
		RedisPrefix:       l.str("GLAS_REDIS_PREFIX"),
		TrustedProxies:    l.prefixes("GLAS_TRUSTED_PROXIES"),
		Hostname:          l.hostname("GLAS_HOSTNAME"),
		LogLevel:          l.logLevel("GLAS_LOG_LEVEL"),
		LogFormat:         l.oneOf("GLAS_LOG_FORMAT", "json", "text"),
		SessionTTL:        l.duration("GLAS_SESSION_TTL", false),
		DrainDelay:        l.duration("GLAS_DRAIN_DELAY", true),
		ShutdownTimeout:   l.duration("GLAS_SHUTDOWN_TIMEOUT", false),
		AdminPasswordFile: l.str("GLAS_ADMIN_PASSWORD_FILE"),
	}
	if c.Addr != "" && c.OpsAddr != "" && port(c.Addr) == port(c.OpsAddr) {
		l.problem("GLAS_OPS_ADDR", "must use a different port from GLAS_ADDR, so the ops endpoints stay off the app port")
	}
	return c
}

func (l *loader) problem(name, msg string) {
	l.problems = append(l.problems, Problem{Var: name, Message: msg})
}

func (l *loader) hasProblem(name string) bool {
	return slices.ContainsFunc(l.problems, func(p Problem) bool { return p.Var == name })
}

func (l *loader) err() error {
	if len(l.problems) == 0 {
		return nil
	}
	order := func(name string) int {
		i := slices.IndexFunc(vars, func(v variable) bool { return v.Name == name })
		if i < 0 {
			return len(vars)
		}
		return i
	}
	problems := slices.Clone(l.problems)
	slices.SortStableFunc(problems, func(a, b Problem) int { return cmp.Compare(order(a.Var), order(b.Var)) })
	return &Error{Problems: problems}
}

// value returns the variable's value from the environment, from its _FILE
// form, or from its default. ok is false when there is no value or a problem
// has been recorded; the caller then has nothing to parse.
func (l *loader) value(name string) (val string, ok bool) {
	i := slices.IndexFunc(vars, func(v variable) bool { return v.Name == name })
	if i < 0 {
		l.problem(name, "internal error: not in the variable table")
		return "", false
	}
	v := vars[i]
	l.used[name] = true

	val, _ = l.lookup(name)
	fileVar := name + "_FILE"
	path, _ := l.lookup(fileVar)
	switch {
	case path != "" && !v.Secret:
		l.problem(name, fileVar+" is not supported; only secrets have a _FILE form")
		return "", false
	case path != "" && val != "":
		l.problem(name, "set "+name+" or "+fileVar+", not both")
		return "", false
	case path != "":
		b, err := os.ReadFile(path) //nolint:gosec // G304: reading the operator's _FILE path is the point.
		if err != nil {
			l.problem(name, fmt.Sprintf("%s: %v", fileVar, err))
			return "", false
		}
		val = strings.TrimRight(string(b), "\r\n")
		if val == "" {
			l.problem(name, fmt.Sprintf("%s: %s is empty", fileVar, path))
			return "", false
		}
	}

	if val == "" {
		val = v.Default
	}
	if val == "" {
		switch {
		case v.Required && v.Secret:
			l.problem(name, "required; set "+name+" or "+fileVar)
		case v.Required:
			l.problem(name, "required")
		}
		return "", false
	}
	return val, true
}

func (l *loader) str(name string) string {
	s, _ := l.value(name)
	return s
}

func (l *loader) publicURL(name string) *url.URL {
	s, ok := l.value(name)
	if !ok {
		return nil
	}
	u, err := url.Parse(s)
	switch {
	case err != nil:
		l.problem(name, fmt.Sprintf("not a valid URL: %v", err))
	case u.Scheme != "http" && u.Scheme != "https":
		l.problem(name, "must start with http:// or https://")
	case u.Hostname() == "":
		l.problem(name, "must include a host")
	case u.User != nil:
		l.problem(name, "must not include a user name or password")
	case (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "":
		l.problem(name, "must not include a path, query or fragment; Glas is served from /")
	default:
		u.Path = ""
		return u
	}
	return nil
}

// secretURL checks the scheme of a URL that carries a password. url.Parse
// quotes its input in errors, so its error text is never passed on.
func (l *loader) secretURL(name string, schemes ...string) Secret {
	s, ok := l.value(name)
	if !ok {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		l.problem(name, "not a valid URL")
		return ""
	}
	if !slices.Contains(schemes, u.Scheme) {
		prefixes := make([]string, len(schemes))
		for i, sc := range schemes {
			prefixes[i] = sc + "://"
		}
		l.problem(name, "must start with "+orList(prefixes))
		return ""
	}
	return Secret(s)
}

func (l *loader) secretKeys(name string) SecretKeys {
	s, ok := l.value(name)
	if !ok {
		return nil
	}
	parts := strings.Split(s, ",")
	keys := make(SecretKeys, 0, len(parts))
	for i, part := range parts {
		part = strings.TrimSpace(part)
		key, err := base64.StdEncoding.DecodeString(part)
		switch {
		case part == "":
			l.problem(name, fmt.Sprintf("key %d is empty", i+1))
		case err != nil:
			l.problem(name, fmt.Sprintf("key %d is not standard base64", i+1))
		case len(key) < minKeyBytes:
			l.problem(name, fmt.Sprintf("key %d is %d bytes; at least %d are needed", i+1, len(key), minKeyBytes))
		default:
			keys = append(keys, key)
		}
	}
	if len(keys) != len(parts) {
		return nil
	}
	return keys
}

func (l *loader) addr(name string) string {
	s, ok := l.value(name)
	if !ok {
		return ""
	}
	if _, _, err := net.SplitHostPort(s); err != nil {
		l.problem(name, fmt.Sprintf("must be host:port, such as :8080: %v", err))
		return ""
	}
	if port(s) == 0 {
		l.problem(name, fmt.Sprintf("%q: the port must be a number from 1 to 65535", s))
		return ""
	}
	return s
}

// port returns the numeric port of a host:port address, or 0.
func port(addr string) int {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return 0
	}
	return n
}

func (l *loader) positiveInt(name string) int {
	s, ok := l.value(name)
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		l.problem(name, fmt.Sprintf("must be a whole number of at least 1, not %q", s))
		return 0
	}
	return n
}

func (l *loader) prefixes(name string) []netip.Prefix {
	s, ok := l.value(name)
	if !ok {
		return nil
	}
	var out []netip.Prefix
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		p, err := netip.ParsePrefix(part)
		if err != nil {
			l.problem(name, fmt.Sprintf("%q is not a CIDR such as 10.0.0.0/8 or 127.0.0.1/32", part))
			continue
		}
		out = append(out, p.Masked())
	}
	return out
}

func (l *loader) hostname(name string) string {
	s, ok := l.value(name)
	if !ok {
		if l.hasProblem(name) {
			return ""
		}
		h, err := l.osHostname()
		if err != nil {
			l.problem(name, fmt.Sprintf("not set, and the OS host name is unavailable: %v", err))
			return ""
		}
		s = h
	}
	if !validHostname(s) {
		l.problem(name, fmt.Sprintf("%q may contain only letters, digits, '.', '-' and '_', at most 253 of them", s))
		return ""
	}
	return s
}

// validHostname keeps the value safe for the X-Glas-Host header and the
// footer: a Kubernetes pod name or an OS host name passes.
func validHostname(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, r := range s {
		ok := r == '.' || r == '-' || r == '_' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func (l *loader) logLevel(name string) slog.Level {
	s, ok := l.value(name)
	if !ok {
		return slog.LevelInfo
	}
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	l.problem(name, fmt.Sprintf("must be debug, info, warn or error, not %q", s))
	return slog.LevelInfo
}

func (l *loader) oneOf(name string, options ...string) string {
	s, ok := l.value(name)
	if !ok {
		return ""
	}
	if !slices.Contains(options, s) {
		l.problem(name, fmt.Sprintf("must be %s, not %q", orList(options), s))
		return ""
	}
	return s
}

func (l *loader) duration(name string, allowZero bool) time.Duration {
	s, ok := l.value(name)
	if !ok {
		return 0
	}
	d, err := time.ParseDuration(s)
	switch {
	case err != nil:
		l.problem(name, fmt.Sprintf("must be a duration such as 5s or 250ms: %v", err))
	case allowZero && d < 0:
		l.problem(name, fmt.Sprintf("must be at least 0, not %s", s))
	case !allowZero && d <= 0:
		l.problem(name, fmt.Sprintf("must be more than 0, not %s", s))
	default:
		return d
	}
	return 0
}

// orList joins options as "a, b or c".
func orList(options []string) string {
	if len(options) < 2 {
		return strings.Join(options, "")
	}
	return strings.Join(options[:len(options)-1], ", ") + " or " + options[len(options)-1]
}
