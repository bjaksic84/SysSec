package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/version"
)

const adminUsage = `Usage: glas admin <command>

Commands:
  create-user --email E --role admin|lecturer [--name N]
      Create a user. The display name defaults to the part of the email
      before the @.
  reset-password --email E
      Set a new password for the user. Every session of theirs stops
      working at once.

Both read the password from the file GLAS_ADMIN_PASSWORD_FILE names, or from
stdin, never from an argument: at a terminal you're asked for it twice,
without echo; otherwise the first line of stdin is read. 15 to 128
characters.

Reads GLAS_DATABASE_URL (or GLAS_DATABASE_URL_FILE).
`

const adminTimeout = time.Minute

// runAdmin is glas admin (spec section 6). stdin is a parameter so tests can
// feed it; run passes os.Stdin.
func runAdmin(args []string, stdin io.Reader, stdout, stderr io.Writer, lookup config.LookupFunc) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, adminUsage)
		return exitUsage
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "create-user":
		u, code := parseCreateUser(rest, stderr)
		if code != exitOK {
			return code
		}
		return withPassword(cmd, stdin, stderr, lookup, func(ctx context.Context, db *store.DB, log *slog.Logger, hash string) int {
			u.PasswordHash = hash
			created, err := db.CreateUser(ctx, u, store.AuditEvent{
				Action: "user.create",
				Meta:   map[string]string{"via": "cli", "role": u.Role},
			})
			switch {
			case errors.Is(err, store.ErrDuplicate):
				fmt.Fprintln(stderr, "glas admin create-user: a user with that email already exists")
				return exitFail
			case err != nil:
				log.Error("create-user failed", "error", err.Error())
				return exitFail
			}
			// The ID, not the email: this may land in a log (spec section 7).
			fmt.Fprintf(stdout, "Created %s %s\n", created.Role, created.ID)
			return exitOK
		})
	case "reset-password":
		email, code := parseResetPassword(rest, stderr)
		if code != exitOK {
			return code
		}
		return withPassword(cmd, stdin, stderr, lookup, func(ctx context.Context, db *store.DB, log *slog.Logger, hash string) int {
			// One transaction: the hash, the stamp that revokes every session
			// (D-060), and the audit event. Valkey isn't
			// needed: revoked sessions are refused, and deleted on next use
			// (D-061).
			u, err := db.ResetPassword(ctx, email, hash, store.AuditEvent{
				Action: "user.password_reset",
				Meta:   map[string]string{"via": "cli"},
			})
			switch {
			case errors.Is(err, store.ErrNotFound):
				fmt.Fprintln(stderr, "glas admin reset-password: no user has that email")
				return exitFail
			case err != nil:
				log.Error("reset-password failed", "error", err.Error())
				return exitFail
			}
			fmt.Fprintf(stdout, "Reset the password of %s %s; its sessions no longer work\n", u.Role, u.ID)
			return exitOK
		})
	default:
		fmt.Fprint(stderr, adminUsage)
		return exitUsage
	}
}

// withPassword loads the configuration, reads and checks the password,
// hashes it with the production parameters, opens the database, and runs do
// with the hash. The password never leaves this function.
func withPassword(cmd string, stdin io.Reader, stderr io.Writer, lookup config.LookupFunc,
	do func(ctx context.Context, db *store.DB, log *slog.Logger, hash string) int,
) int {
	cfg, err := config.LoadAdmin(lookup)
	if err != nil {
		fmt.Fprintf(stderr, "glas admin: %v\n", err)
		return exitFail
	}
	password, err := readPassword(cfg.PasswordFile, stdin, stderr)
	if err == nil {
		err = auth.CheckPassword(password)
	}
	if err != nil {
		fmt.Fprintf(stderr, "glas admin %s: %v\n", cmd, err)
		return exitFail
	}
	log := newLogger(stderr, cfg.LogLevel, cfg.LogFormat, cfg.Hostname, version.Get())

	ctx, cancel := context.WithTimeout(context.Background(), adminTimeout)
	defer cancel()
	hasher, err := auth.NewHasher(auth.DefaultParams)
	if err != nil {
		log.Error(cmd+" failed", "error", err.Error())
		return exitFail
	}
	hash := hasher.Hash(password)
	db, err := store.Open(ctx, cfg.DatabaseURL, 2)
	if err != nil {
		log.Error(cmd+" failed", "error", err.Error())
		return exitFail
	}
	defer db.Close()
	return do(ctx, db, log, hash)
}

// parseResetPassword reads reset-password's one flag. As with create-user,
// errors never repeat an argument.
func parseResetPassword(args []string, stderr io.Writer) (string, int) {
	fs := flag.NewFlagSet("reset-password", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	email := fs.String("email", "", "")
	usage := func(msg string) (string, int) {
		fmt.Fprintf(stderr, "glas admin reset-password: %s\n\n%s", msg, adminUsage)
		return "", exitUsage
	}
	if err := fs.Parse(args); err != nil {
		return usage(err.Error()) // names the flag, never its value
	}
	switch {
	case fs.NArg() > 0:
		return usage("reset-password takes no arguments besides its flags; the password comes from GLAS_ADMIN_PASSWORD_FILE or stdin")
	case *email == "":
		return usage("--email is required")
	case !validEmail(*email):
		return usage("--email must be a plain address such as ana@example.org")
	}
	return *email, exitOK
}

// parseCreateUser reads the flags. Errors never repeat an argument: a
// password typed as one would land in the terminal's scrollback twice.
func parseCreateUser(args []string, stderr io.Writer) (store.NewUser, int) {
	fs := flag.NewFlagSet("create-user", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	email := fs.String("email", "", "")
	role := fs.String("role", "", "")
	name := fs.String("name", "", "")
	usage := func(msg string) (store.NewUser, int) {
		fmt.Fprintf(stderr, "glas admin create-user: %s\n\n%s", msg, adminUsage)
		return store.NewUser{}, exitUsage
	}
	if err := fs.Parse(args); err != nil {
		return usage(err.Error()) // names the flag, never its value
	}
	switch {
	case fs.NArg() > 0:
		return usage("create-user takes no arguments besides its flags; the password comes from GLAS_ADMIN_PASSWORD_FILE or stdin")
	case *email == "":
		return usage("--email is required")
	case !validEmail(*email):
		return usage("--email must be a plain address such as ana@example.org")
	case *role != store.RoleAdmin && *role != store.RoleLecturer:
		return usage("--role must be admin or lecturer")
	}
	display := strings.TrimSpace(*name)
	if display == "" {
		display = defaultDisplayName(*email)
	}
	if !auth.ValidDisplayName(display) {
		return usage("--name may have at most 80 characters")
	}
	return store.NewUser{Email: *email, Role: *role, DisplayName: display}, exitOK
}

func validEmail(s string) bool { return auth.ValidEmail(s) }

// defaultDisplayName is the part of the email before the @, at most 80
// characters. The rules live in auth, which /admin/users shares.
func defaultDisplayName(email string) string { return auth.DefaultDisplayName(email) }

// readPassword reads the password from the file, from a terminal without
// echo (asked twice), or from the first line of stdin.
func readPassword(file string, stdin io.Reader, prompt io.Writer) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file) //nolint:gosec // G304: GLAS_ADMIN_PASSWORD_FILE names the file on purpose.
		if err != nil {
			return "", fmt.Errorf("GLAS_ADMIN_PASSWORD_FILE: %w", err)
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(prompt, "Password: ")
		first, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(prompt)
		if err != nil {
			return "", fmt.Errorf("read the password: %w", err)
		}
		fmt.Fprint(prompt, "Password again: ")
		second, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(prompt)
		if err != nil {
			return "", fmt.Errorf("read the password: %w", err)
		}
		if string(first) != string(second) {
			return "", errors.New("the two passwords differ")
		}
		return string(first), nil
	}
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read the password from stdin: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}
