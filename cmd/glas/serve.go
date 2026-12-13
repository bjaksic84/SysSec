package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/bjaksic84/glas/internal/auth"
	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/httpx"
	"github.com/bjaksic84/glas/internal/kv"
	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/rooms"
	"github.com/bjaksic84/glas/internal/store"
	"github.com/bjaksic84/glas/internal/version"
	"github.com/bjaksic84/glas/internal/web"
)

// runServe runs the web server until SIGTERM or SIGINT, then drains. A second
// signal during the drain stops the process at once.
func runServe(stdout, stderr io.Writer, lookup config.LookupFunc) int {
	cfg, err := config.Load(lookup)
	if err != nil {
		fmt.Fprintf(stderr, "glas serve: %v\n", err)
		return exitFail
	}
	info := version.Get()
	log := newLogger(stdout, cfg.LogLevel, cfg.LogFormat, cfg.Hostname, info)
	m := metrics.New(info)

	srv, err := httpx.New(httpx.Options{
		Addr:            cfg.Addr,
		OpsAddr:         cfg.OpsAddr,
		PublicURL:       cfg.PublicURL,
		Hostname:        cfg.Hostname,
		Version:         info,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Metrics:         m,
	})
	if err != nil {
		log.Error("start", "error", err.Error())
		return exitFail
	}
	pages, err := web.New(web.Options{Version: info.Version, Hostname: cfg.Hostname, Accent: info.Accent, Logger: log})
	if err != nil {
		log.Error("start", "error", err.Error())
		return exitFail
	}

	// Neither client connects yet: glas serve starts while Postgres or Valkey
	// is still coming up, /readyz reports them until they answer, and /livez
	// never asks (D-009). Both close after the drain.
	db, err := store.Open(context.Background(), cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		log.Error("start", "error", err.Error())
		return exitFail
	}
	defer db.Close()
	kv.SetLogger(log)
	valkey, err := kv.Open(cfg.RedisURL, cfg.RedisPrefix)
	if err != nil {
		log.Error("start", "error", err.Error())
		return exitFail
	}
	defer func() { _ = valkey.Close() }()
	srv.AddReadyCheck("postgres", db.Ping)
	srv.AddReadyCheck("valkey", valkey.Ping)

	// Sign-in (spec section 7).
	hasher, err := auth.NewHasher(auth.DefaultParams)
	if err != nil {
		log.Error("start", "error", err.Error())
		return exitFail
	}
	accounts, err := auth.New(auth.Options{
		DB:             db,
		Sessions:       auth.NewSessions(valkey, cfg.SessionTTL),
		Limiter:        kv.NewLimiter(valkey, cfg.SecretKeys[0]),
		Hasher:         hasher,
		Pages:          pages,
		TrustedProxies: cfg.TrustedProxies,
		Metrics:        m,
		Logger:         log,
		PlainCookies:   auth.PlainCookies(cfg.PublicURL),
	})
	if err != nil {
		log.Error("start", "error", err.Error())
		return exitFail
	}
	srv.Handle("GET /login", accounts.LoginPage())
	srv.Handle("POST /login", accounts.Login())
	srv.Handle("POST /logout", accounts.Logout())

	// Snapshots: what a participant sees of a room, read from Postgres
	// (D-088, D-151).
	snapshots := rooms.NewSnapshots(db)

	// Rooms, polls and participants (spec section 6).
	host, err := rooms.New(rooms.Options{
		DB:        db,
		Auth:      accounts,
		Pages:     pages,
		Limiter:   kv.NewLimiter(valkey, cfg.SecretKeys[0]),
		Metrics:   m,
		Logger:    log,
		PublicURL: cfg.PublicURL,
		Snapshots: snapshots,
	})
	if err != nil {
		log.Error("start", "error", err.Error())
		return exitFail
	}
	participants, err := rooms.NewParticipants(rooms.ParticipantOptions{
		DB:             db,
		Pages:          pages,
		Limiter:        kv.NewLimiter(valkey, cfg.SecretKeys[0]),
		Metrics:        m,
		Logger:         log,
		Snapshots:      snapshots,
		Cookies:        rooms.NewParticipantCookies(cfg.SecretKeys),
		TrustedProxies: cfg.TrustedProxies,
		PlainCookies:   auth.PlainCookies(cfg.PublicURL),
	})
	if err != nil {
		log.Error("start", "error", err.Error())
		return exitFail
	}
	for _, rt := range append(host.Routes(), participants.Routes()...) {
		srv.Handle(rt.Pattern, rt.Handler)
	}

	srv.Handle("GET /{$}", pages.Home())
	srv.Handle("GET /static/", pages.Static())
	// GET only, so a wrong method on a real route still gets 405 from the mux.
	srv.Handle("GET /", pages.NotFound())

	// The drain starts only after the default signal handling is back, so a
	// second signal during the drain always ends the process. Cancelling the
	// drain's context from the same goroutine, after stop, guarantees the
	// order; two goroutines woken by one signal didn't.
	sig, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-sig.Done()
		stop() // restore default handling: a second signal ends the process
		cancel()
	}()

	log.Info("starting",
		"commit", info.Commit,
		"accent", info.Accent,
		"public_url", cfg.PublicURL.String(),
		"drain_delay", cfg.DrainDelay.String(),
		"shutdown_timeout", cfg.ShutdownTimeout.String(),
	)
	if err := srv.Run(ctx); err != nil {
		log.Error("stopped", "error", err.Error())
		return exitFail
	}
	return exitOK
}

// newLogger writes JSON (or text) to stdout. Every line carries host and
// version; nothing here logs a secret, cookie, token or IP address.
func newLogger(w io.Writer, level slog.Level, format, host string, info version.Info) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewJSONHandler(w, opts)
	if format == "text" {
		h = slog.NewTextHandler(w, opts)
	}
	return slog.New(h).With("host", host, "version", info.Version)
}
