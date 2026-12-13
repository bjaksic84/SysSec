package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bjaksic84/glas/internal/config"
)

// /readyz shows the check's error text (D-025), so it's a fixed message and
// never the driver's, which can carry the user, the database or the host
// (D-040).
func TestPingErrorIsFixedText(t *testing.T) {
	t.Parallel()
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"deadline", context.Background(), fmt.Errorf("dial: %w", context.DeadlineExceeded), "no answer in time"},
		{"probe gave up", expired, errors.New("anything"), "no answer in time"},
		{"wrong password", context.Background(), fmt.Errorf("connect: %w", &pgconn.PgError{Code: "28P01", Message: "password authentication failed for user \"glas\""}), "authentication failed"},
		{"no such role", context.Background(), &pgconn.PgError{Code: "28000", Message: "role \"x\" does not exist"}, "authentication failed"},
		{"no such database", context.Background(), &pgconn.PgError{Code: "3D000", Message: "database \"glas\" does not exist"}, "database does not exist"},
		{"anything else", context.Background(), errors.New("failed to connect to `user=glas database=glas`: 10.0.0.5:5432: refused"), "connection failed"},
	}
	for _, tt := range tests {
		got := pingError(tt.ctx, tt.err)
		if got == nil || got.Error() != tt.want {
			t.Errorf("%s: pingError() = %v, want %q", tt.name, got, tt.want)
		}
	}
}

// A URL that doesn't parse is reported without echoing it: it may hold the
// password.
func TestInvalidURLIsNotEchoed(t *testing.T) {
	t.Parallel()
	const password = "s3cret-Pa55"
	url := config.Secret("postgres://glas:" + password + "@127.0.0.1:5432/glas?sslmode=bogus")
	if _, err := Open(t.Context(), url, 4); err == nil || strings.Contains(err.Error(), password) {
		t.Errorf("Open() error = %v; want an error without the password", err)
	}
	if _, err := NewMigrator(url, nil); err == nil || strings.Contains(err.Error(), password) {
		t.Errorf("NewMigrator() error = %v; want an error without the password", err)
	}
}
