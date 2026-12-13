package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/version"
	"github.com/bjaksic84/glas/migrations"
)

const migrateUsage = `Usage: glas migrate [up|status]

  up       apply every pending migration; the default
  status   list every migration, applied or pending

Reads GLAS_DATABASE_URL (or GLAS_DATABASE_URL_FILE). Concurrent runs are
safe: they take turns on a Postgres advisory lock.
`

// migrateTimeout bounds a whole run: up to two minutes waiting for another
// run's lock, then the migrations themselves.
const migrateTimeout = 10 * time.Minute

// runMigrate is glas migrate (spec section 6). up logs JSON, like every
// process; status prints a table for people.
func runMigrate(args []string, stdout, stderr io.Writer, lookup config.LookupFunc) int {
	// No arguments means up; anything but one "up" or "status" is a usage error.
	action := cmp.Or(strings.Join(args, " "), "up")
	if action != "up" && action != "status" {
		fmt.Fprint(stderr, migrateUsage)
		return exitUsage
	}

	cfg, err := config.LoadMigrate(lookup)
	if err != nil {
		fmt.Fprintf(stderr, "glas migrate: %v\n", err)
		return exitFail
	}
	log := newLogger(stdout, cfg.LogLevel, cfg.LogFormat, cfg.Hostname, version.Get())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()

	m, err := store.NewMigrator(cfg.DatabaseURL, migrations.FS)
	if err != nil {
		log.Error("migrate failed", "error", err.Error())
		return exitFail
	}
	defer func() { _ = m.Close() }()

	if action == "status" {
		list, err := m.Status(ctx)
		if err != nil {
			log.Error("migrate status failed", "error", err.Error())
			return exitFail
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(tw, "Applied at\tMigration")
		for _, s := range list {
			at := "pending"
			if s.Applied {
				at = s.AppliedAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(tw, "%s\t%s\n", at, s.Name)
		}
		_ = tw.Flush()
		return exitOK
	}

	log.Info("migrating")
	applied, err := m.Up(ctx)
	if err != nil {
		// goose and pgx errors name migrations, SQL errors, the user and the
		// host, never the password; the URL itself never reaches them.
		log.Error("migrate failed", "error", err.Error())
		return exitFail
	}
	for _, a := range applied {
		log.Info("applied", "migration", a.Name, "duration_ms", a.Duration.Milliseconds())
	}
	log.Info("migrations up to date", "applied", len(applied))
	return exitOK
}
