// Command api runs the notes API.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/exaring/otelpgx"
	"go.opentelemetry.io/otel"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/config"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/db"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/observability"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/server"
)

const (
	// serviceName names the service in its telemetry: the OTel resource and
	// the meter of the business metrics.
	serviceName = "notes-api"
	// readHeaderTimeout bounds how long a client may take to send its
	// request headers.
	readHeaderTimeout = 5 * time.Second
	// jwksHTTPTimeout bounds one fetch of the identity provider's JWKS. It is
	// deliberately not the inbound request timeout: raising that one must not
	// lengthen outbound calls.
	jwksHTTPTimeout = 10 * time.Second
)

func main() {
	if err := run(context.Background(), os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run assembles the service from its dependencies, serves until ctx is
// cancelled or the process receives SIGINT or SIGTERM, and then shuts down in
// order: the HTTP server, the connection pool, the telemetry. Whatever was
// opened before a failed start is closed the same way. The error it returns
// joins the failure with the errors of the shutdown steps.
func run(ctx context.Context, getenv func(string) string, stdout io.Writer) (err error) {
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	logger := observability.NewLogger(stdout)

	// Registered before anything listens, so there is no moment at which the
	// service answers requests while a signal still takes its default action.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Setup installs the global providers that db.Open, otelpgx.RecordStats,
	// the meter below and server.NewServer all bind to, so it comes first.
	metricsHandler, otelShutdown, err := observability.Setup(ctx, serviceName)
	if err != nil {
		return fmt.Errorf("set up telemetry: %w", err)
	}
	defer func() {
		// ctx is already cancelled here. The flush gets its own allowance
		// rather than what the HTTP drain left over.
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
		defer cancel()
		err = errors.Join(err, otelShutdown(flushCtx))
	}()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	if err := otelpgx.RecordStats(pool); err != nil {
		return fmt.Errorf("record pool statistics: %w", err)
	}

	// The verifier fetches the JWKS once here. A failure ends the start
	// before an http.Server exists, so nothing has listened.
	verifier, err := auth.NewVerifier(ctx, cfg.OIDCIssuerURL, cfg.OIDCJWKSURL, cfg.OIDCAudience,
		&http.Client{Timeout: jwksHTTPTimeout})
	if err != nil {
		return fmt.Errorf("create token verifier: %w", err)
	}

	metrics, err := observability.NewMetrics(otel.Meter(serviceName))
	if err != nil {
		return fmt.Errorf("create metrics: %w", err)
	}

	store := note.NewStore(pool)
	svc := note.NewService(store, time.Now)
	notes := note.NewHandler(svc, metrics)

	handler, err := server.NewServer(server.Deps{
		Notes:          notes,
		Verifier:       verifier,
		DB:             pool,
		Metrics:        metricsHandler,
		OnAuthFail:     metrics.AuthFailed,
		Logger:         logger,
		RequestTimeout: cfg.RequestTimeout,
	})
	if err != nil {
		return fmt.Errorf("build HTTP handler: %w", err)
	}

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	// Buffered, so the goroutine can deliver http.ErrServerClosed and exit
	// after run has stopped receiving.
	listenErr := make(chan error, 1)
	go func() { listenErr <- srv.ListenAndServe() }()

	select {
	case err := <-listenErr:
		// Returned before any stop request: the listener itself failed.
		return fmt.Errorf("listen on %s: %w", cfg.HTTPAddr, err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down HTTP server: %w", err)
	}
	return nil
}
