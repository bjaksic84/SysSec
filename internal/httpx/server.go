// Package httpx runs Glas's two HTTP servers: the app server, and the ops
// server for /livez, /readyz and /metrics. It owns the middleware every
// response goes through and the graceful drain of spec section 4.
package httpx

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bjaksic84/glas/internal/metrics"
	"github.com/bjaksic84/glas/internal/version"
)

// Server timeouts from spec section 7. The write timeout is server-wide, so
// an SSE handler clears it for its own request with
// http.ResponseController.SetWriteDeadline(time.Time{}). The read timeout
// can't cut a stream short: net/http clears the read deadline once the
// request has been read.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 15 * time.Second
	writeTimeout      = 15 * time.Second
	idleTimeout       = 120 * time.Second

	// opsShutdownTimeout bounds the ops server's shutdown, which comes after
	// the app server's.
	opsShutdownTimeout = 2 * time.Second
)

// Options configure a Server. glas serve fills them from config.Config.
type Options struct {
	Addr            string   // app listener, GLAS_ADDR
	OpsAddr         string   // ops listener, GLAS_OPS_ADDR
	PublicURL       *url.URL // trusted origin for the cross-origin check
	Hostname        string   // X-Glas-Host and /version
	Version         version.Info
	DrainDelay      time.Duration
	ShutdownTimeout time.Duration
	Logger          *slog.Logger
	Metrics         *metrics.Metrics
}

// Server is the app server and the ops server of one glas serve process.
type Server struct {
	opts     Options
	mux      *http.ServeMux
	opsMux   *http.ServeMux
	cop      *http.CrossOriginProtection
	ready    *readiness
	draining atomic.Bool
	// patterns holds every registered route pattern. Only these become route
	// labels: for a CONNECT trailing-slash redirect the mux puts the request's
	// own path in r.Pattern.
	patterns sync.Map
	// writeTimeout is the server-wide write timeout; tests shorten it.
	writeTimeout time.Duration
}

// New builds a Server and registers /version on the app mux and /livez,
// /readyz and /metrics on the ops mux.
func New(opts Options) (*Server, error) {
	switch {
	case opts.Logger == nil:
		return nil, errors.New("httpx: Options.Logger is required")
	case opts.Metrics == nil:
		return nil, errors.New("httpx: Options.Metrics is required")
	case opts.PublicURL == nil:
		return nil, errors.New("httpx: Options.PublicURL is required")
	}
	cop := http.NewCrossOriginProtection()
	origin := opts.PublicURL.Scheme + "://" + opts.PublicURL.Host
	if err := cop.AddTrustedOrigin(origin); err != nil {
		return nil, fmt.Errorf("httpx: trusted origin %q: %w", origin, err)
	}
	s := &Server{
		opts:         opts,
		mux:          http.NewServeMux(),
		opsMux:       http.NewServeMux(),
		cop:          cop,
		ready:        newReadiness(),
		writeTimeout: writeTimeout,
	}
	s.Handle("GET /version", http.HandlerFunc(s.handleVersion))
	s.handleOps("GET /livez", http.HandlerFunc(handleLivez))
	s.handleOps("GET /readyz", http.HandlerFunc(s.handleReadyz))
	s.handleOps("GET /metrics", opts.Metrics.Handler())
	return s, nil
}

// Handle registers an app route, with the same patterns as http.ServeMux.
// Call it before Run.
func (s *Server) Handle(pattern string, h http.Handler) {
	s.mux.Handle(pattern, h)
	s.patterns.Store(pattern, true)
}

func (s *Server) handleOps(pattern string, h http.Handler) {
	s.opsMux.Handle(pattern, h)
	s.patterns.Store(pattern, true)
}

// Run listens on Options.Addr and Options.OpsAddr, serves until ctx ends,
// then drains. It returns nil after a clean drain.
func (s *Server) Run(ctx context.Context) error {
	var lc net.ListenConfig
	appLn, err := lc.Listen(ctx, "tcp", s.opts.Addr)
	if err != nil {
		return fmt.Errorf("listen on GLAS_ADDR: %w", err)
	}
	opsLn, err := lc.Listen(ctx, "tcp", s.opts.OpsAddr)
	if err != nil {
		_ = appLn.Close()
		return fmt.Errorf("listen on GLAS_OPS_ADDR: %w", err)
	}
	return s.Serve(ctx, appLn, opsLn)
}

// Serve is Run on listeners the caller opened. If a server fails while
// serving, Serve drains as it would on SIGTERM, then returns the failure.
func (s *Server) Serve(ctx context.Context, appLn, opsLn net.Listener) error {
	app := s.newHTTPServer(s.appHandler())
	ops := s.newHTTPServer(s.opsHandler())
	errs := make(chan error, 2)
	go func() { errs <- serve(ops, opsLn) }()
	go func() { errs <- serve(app, appLn) }()
	s.opts.Logger.Info("serving", "addr", appLn.Addr().String(), "ops_addr", opsLn.Addr().String())

	pending := 2 // serve goroutines that haven't reported yet
	var failed error
	select {
	case <-ctx.Done():
	case failed = <-errs:
		pending--
		s.opts.Logger.Error("a server failed; draining", "error", failed.Error())
	}
	drainErr := s.drain(app, ops)
	for ; pending > 0; pending-- {
		select {
		case err := <-errs:
			if err != nil {
				s.opts.Logger.Error("server error", "error", err.Error())
				failed = errors.Join(failed, err)
			}
		case <-time.After(opsShutdownTimeout):
			pending = 0
		}
	}
	return errors.Join(failed, drainErr)
}

func (s *Server) newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      s.writeTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          s.errorLog(),
	}
}

// ipAddress matches the client addresses net/http writes into its own error
// messages ("http: panic serving 203.0.113.7:51234"), IPv4 or [IPv6].
var ipAddress = regexp.MustCompile(`\[[0-9A-Fa-f:.%]+\](:\d+)?|\b\d{1,3}(\.\d{1,3}){3}(:\d+)?\b`)

// errorLog sends net/http's own messages to the JSON log at warn level, with
// IP addresses removed (spec section 7: no IP addresses in logs).
func (s *Server) errorLog() *log.Logger {
	return log.New(redactingWriter{s.opts.Logger}, "", 0)
}

type redactingWriter struct{ log *slog.Logger }

func (w redactingWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(ipAddress.ReplaceAllString(string(p), "[address]"))
	w.log.Warn(msg, "source", "net/http")
	return len(p), nil
}

func serve(srv *http.Server, ln net.Listener) error {
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve on %s: %w", ln.Addr(), err)
	}
	return nil
}

// drain runs spec section 4's steps after SIGTERM.
func (s *Server) drain(app, ops *http.Server) error {
	log := s.opts.Logger

	// 1. Leave rotation: /readyz answers 503 from now on.
	s.draining.Store(true)
	s.opts.Metrics.Draining.Set(1)
	log.Info("draining", "drain_delay", s.opts.DrainDelay.String(), "shutdown_timeout", s.opts.ShutdownTimeout.String())

	// 2. Keep serving while the proxy or Ingress stops sending traffic here.
	time.Sleep(s.opts.DrainDelay)

	// 3. Stop accepting, and wait for requests in flight, at most
	// GLAS_SHUTDOWN_TIMEOUT.
	ctx, cancel := context.WithTimeout(context.Background(), s.opts.ShutdownTimeout)
	defer cancel()
	err := app.Shutdown(ctx)
	if err != nil {
		log.Error("shutdown timeout: requests still in flight were cut off", "error", err.Error())
		_ = app.Close()
	}

	// 4. The ops server goes last, so /livez answers throughout.
	opsCtx, opsCancel := context.WithTimeout(context.Background(), opsShutdownTimeout)
	defer opsCancel()
	if opsErr := ops.Shutdown(opsCtx); opsErr != nil {
		_ = ops.Close()
	}

	if err != nil {
		return fmt.Errorf("drain: %w", err)
	}
	log.Info("drained")
	return nil
}
