// Package server assembles the HTTP handler: the global middleware chain, the
// public routes and the protected routes generated from api/openapi.yaml.
package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/go-chi/chi/v5"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/edwardrockkuma/go-clean-notes-api/api"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/note/noteapi"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/httpx"
	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/observability"
)

// Pinger is what /readyz needs from the database. *pgxpool.Pool satisfies it.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Deps is everything NewServer wires together.
type Deps struct {
	Notes    *note.Handler
	Verifier *auth.Verifier
	DB       Pinger
	// Metrics serves GET /metrics (Task 7's Prometheus handler). It is not
	// note.Metrics.
	Metrics http.Handler
	// OnAuthFail is told why a presented token was refused. May be nil.
	OnAuthFail     func(context.Context, auth.Reason)
	Logger         *slog.Logger
	RequestTimeout time.Duration
}

// NewServer returns the application's http.Handler, or an error when d is
// incomplete or the embedded OpenAPI spec cannot be loaded.
func NewServer(d Deps) (http.Handler, error) {
	return newServer(d, api.Spec)
}

// newServer is NewServer with the spec as a parameter, so a test can hand it
// a broken one. On any error it returns a nil handler, never a half-built one.
func newServer(d Deps, spec []byte) (http.Handler, error) {
	if err := d.check(); err != nil {
		return nil, err
	}
	validator, err := requestValidator(spec)
	if err != nil {
		return nil, err
	}

	r := chi.NewRouter()
	// otelhttp binds the global MeterProvider here, so observability.Setup
	// must have run first (docs/decisions.md D9).
	tracing, routeTag := otelhttp.NewMiddleware("notes-api"), observability.RouteTag
	// chi requires every root Use before the first route.
	r.Use(
		httpx.Recover(d.Logger),
		httpx.RequestID,
		tracing,
		routeTag,
		httpx.Log(d.Logger),
		httpx.Timeout(d.RequestTimeout),
		auth.Authenticate(d.Verifier, d.OnAuthFail, unauthorized),
		annotateUser,
	)

	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		httpx.WriteProblem(w, req, http.StatusNotFound, "no route for this path")
	})
	// A custom 405 handler loses the methods chi computed, so the Allow
	// header RFC 9110 requires is rebuilt by probing the tree.
	r.MethodNotAllowed(func(w http.ResponseWriter, req *http.Request) {
		path := cmp.Or(req.URL.RawPath, req.URL.Path)
		for _, m := range []string{
			http.MethodGet, http.MethodHead, http.MethodPost,
			http.MethodPut, http.MethodPatch, http.MethodDelete,
		} {
			if r.Match(chi.NewRouteContext(), m, path) {
				w.Header().Add("Allow", m)
			}
		}
		httpx.WriteProblem(w, req, http.StatusMethodNotAllowed, "method not allowed")
	})

	// Public routes.
	r.Get("/healthz", healthz)
	r.Get("/readyz", readyz(d.DB, d.Logger))
	r.Method(http.MethodGet, "/metrics", d.Metrics)

	// Protected routes: a user is required before the request is even
	// checked against the contract.
	strict := noteapi.NewStrictHandlerWithOptions(d.Notes, nil, noteapi.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  d.Notes.RequestErrorHandler,
		ResponseErrorHandlerFunc: d.Notes.ErrorHandler,
	})
	r.Group(func(g chi.Router) {
		g.Use(auth.RequireUser(unauthorized), validator)
		noteapi.HandlerWithOptions(strict, noteapi.ChiServerOptions{
			BaseRouter: g,
			// Path and query binding errors (an id that is not a UUID)
			// become 400 problems instead of plain text.
			ErrorHandlerFunc: d.Notes.RequestErrorHandler,
		})
	})

	return r, nil
}

// check reports every missing dependency at once. A nil here would otherwise
// surface as a panic on the first request, turned into a 500 by Recover.
func (d Deps) check() error {
	var errs []error
	if d.Notes == nil {
		errs = append(errs, errors.New("server: Deps.Notes is nil"))
	}
	if d.Verifier == nil {
		errs = append(errs, errors.New("server: Deps.Verifier is nil"))
	}
	if d.DB == nil {
		errs = append(errs, errors.New("server: Deps.DB is nil"))
	}
	if d.Metrics == nil {
		errs = append(errs, errors.New("server: Deps.Metrics is nil"))
	}
	if d.Logger == nil {
		errs = append(errs, errors.New("server: Deps.Logger is nil"))
	}
	if d.RequestTimeout <= 0 {
		errs = append(errs, fmt.Errorf("server: Deps.RequestTimeout is %v, want > 0", d.RequestTimeout))
	}
	return errors.Join(errs...)
}

// requestValidator loads spec and returns the OpenAPI request validator.
// nethttp-middleware panics when it cannot build its router, and
// doc.Validate does not parse server URLs, so the router is built here first
// and its error returned.
func requestValidator(spec []byte) (func(http.Handler) http.Handler, error) {
	doc, err := openapi3.NewLoader().LoadFromData(spec)
	if err != nil {
		return nil, fmt.Errorf("server: load OpenAPI spec: %w", err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		return nil, fmt.Errorf("server: validate OpenAPI spec: %w", err)
	}
	if _, err := gorillamux.NewRouter(doc); err != nil {
		return nil, fmt.Errorf("server: build OpenAPI router: %w", err)
	}
	return nethttpmiddleware.OapiRequestValidatorWithOptions(doc, &nethttpmiddleware.Options{
		Options: openapi3filter.Options{
			// Set explicitly: authentication belongs to auth.Authenticate
			// alone, and kin-openapi's default is not something to rely on.
			AuthenticationFunc: openapi3filter.NoopAuthenticationFunc,
		},
		ErrorHandlerWithOpts: validationFailed,
	}), nil
}

// validationFailed answers every validation failure with a 400 problem whose
// detail is the first line of the error: where the request breaks the
// contract, without the schema dump that follows.
func validationFailed(_ context.Context, err error, w http.ResponseWriter, r *http.Request, _ nethttpmiddleware.ErrorHandlerOpts) {
	detail, _, _ := strings.Cut(err.Error(), "\n")
	httpx.WriteProblem(w, r, http.StatusBadRequest, detail)
}

// unauthorized writes the 401 body; auth has already set WWW-Authenticate.
func unauthorized(w http.ResponseWriter, r *http.Request) {
	httpx.WriteProblem(w, r, http.StatusUnauthorized, "missing or invalid bearer token")
}

// annotateUser puts the authenticated user's ID on the access log line. It
// lives here because auth does not import httpx.
func annotateUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, ok := auth.UserFrom(r.Context()); ok {
			httpx.Annotate(r.Context(), "user_id", u.ID)
		}
		next.ServeHTTP(w, r)
	})
}
