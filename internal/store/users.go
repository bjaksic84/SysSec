package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// queryTimeout bounds every query here. Request contexts have no deadline of
// their own, and every Postgres call needs one (CLAUDE.md).
const queryTimeout = 5 * time.Second

var (
	// ErrNotFound means no row matched, including for a malformed ID.
	ErrNotFound = errors.New("store: not found")
	// ErrDuplicate means a unique constraint refused the row.
	ErrDuplicate = errors.New("store: already exists")
)

// canonicalUUID is a UUID as Postgres prints it, in either case.
var canonicalUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Roles of users (spec section 2).
const (
	RoleAdmin    = "admin"
	RoleLecturer = "lecturer"
)

// User is a lecturer or an admin.
type User struct {
	ID           string
	Email        string
	PasswordHash string
	Role         string
	DisplayName  string
	// SessionsValidAfter moves forward on every password reset. A session is
	// valid only while it carries the value its sign-in read (D-060). nil
	// until the first reset.
	SessionsValidAfter *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// Admin reports whether the user is an admin.
func (u User) Admin() bool { return u.Role == RoleAdmin }

// NewUser is what CreateUser needs.
type NewUser struct {
	Email        string
	PasswordHash string
	Role         string
	DisplayName  string
}

const userColumns = "id, email, password_hash, role, display_name, sessions_valid_after, created_at, updated_at"

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.Role, &u.DisplayName, &u.SessionsValidAfter, &u.CreatedAt, &u.UpdatedAt)
	return u, err
}

// CreateUser inserts the user and an audit event in one transaction. The
// event's target becomes user:<new id>. A taken email gives ErrDuplicate.
func (db *DB) CreateUser(ctx context.Context, nu NewUser, e AuditEvent) (User, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	u, err := scanUser(tx.QueryRow(ctx,
		"INSERT INTO users (email, password_hash, role, display_name) VALUES ($1, $2, $3, $4) RETURNING "+userColumns,
		nu.Email, nu.PasswordHash, nu.Role, nu.DisplayName))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
		return User{}, ErrDuplicate
	}
	if err != nil {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	e.Target = "user:" + u.ID
	if err := insertAudit(ctx, tx, e); err != nil {
		return User{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	return u, nil
}

// UserByEmail finds a user regardless of the email's case.
func (db *DB) UserByEmail(ctx context.Context, email string) (User, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	u, err := scanUser(db.pool.QueryRow(ctx, "SELECT "+userColumns+" FROM users WHERE email = $1", email))
	return u, notFound("user by email", err)
}

// UserByID finds a user. A malformed ID is ErrNotFound, like a missing one.
func (db *DB) UserByID(ctx context.Context, id string) (User, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	u, err := scanUser(db.pool.QueryRow(ctx, "SELECT "+userColumns+" FROM users WHERE id = $1", id))
	return u, notFound("user by id", err)
}

// nextStamp moves sessions_valid_after forward: to the clock at the update,
// or a microsecond past its last value if that is later, as after a
// failover to a server whose clock is behind. GREATEST ignores NULL, so the
// first one is the clock (D-060).
const nextStamp = "greatest(clock_timestamp(), sessions_valid_after + interval '1 microsecond')"

// ResetPassword sets a new hash, moves the stamp, which ends every session
// of the user, and writes e with the target user:<id>, in one transaction.
// An unknown email gives ErrNotFound.
func (db *DB) ResetPassword(ctx context.Context, email, hash string, e AuditEvent) (User, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return User{}, fmt.Errorf("reset password: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	u, err := scanUser(tx.QueryRow(ctx, "UPDATE users SET password_hash = $2, sessions_valid_after = "+nextStamp+
		", updated_at = now() WHERE email = $1 RETURNING "+userColumns, email, hash))
	if err := notFound("reset password", err); err != nil {
		return User{}, err
	}
	e.Target = "user:" + u.ID
	if err := insertAudit(ctx, tx, e); err != nil {
		return User{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("reset password: %w", err)
	}
	return u, nil
}

// notFound maps "no rows" and a malformed UUID to ErrNotFound.
func notFound(what string, err error) error {
	var pgErr *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case errors.As(err, &pgErr) && pgErr.Code == "22P02": // invalid_text_representation
		return ErrNotFound
	default:
		return fmt.Errorf("%s: %w", what, err)
	}
}
