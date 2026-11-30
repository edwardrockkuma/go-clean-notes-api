package httpx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"
	"uuid"

	"github.com/go-chi/chi/v5"
)

// maxRequestIDLen is the longest client-supplied X-Request-Id kept as is.
const maxRequestIDLen = 64

// unmatchedRoute is what Log records when no route matched, the same word
// Task 7 uses for spans and metrics. The raw path is never logged in its place.
const unmatchedRoute = "unmatched"

// Recover turns a panic in a later handler into a 500 Problem Details
// response, logging the panic value and stack on log. http.ErrAbortHandler is
// re-panicked untouched: net/http treats it as a deliberate abort.
func Recover(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}
				log.ErrorContext(r.Context(), "panic",
					"panic", fmt.Sprint(v),
					"stack", string(debug.Stack()),
				)
				WriteProblem(w, r, http.StatusInternalServerError, "internal error")
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// requestIDKey is the context key RequestID stores the ID under.
type requestIDKey struct{}

// RequestID keeps the request's X-Request-Id when it is usable and replaces it
// with a fresh uuid.NewV7 otherwise, puts the value in the context and echoes
// it on the response. Usable means 1 to 64 bytes, every one printable ASCII
// (0x20 to 0x7E).
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if !usableRequestID(id) {
			id = uuid.NewV7().String()
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// usableRequestID reports whether a client-supplied request ID may be kept.
func usableRequestID(id string) bool {
	if len(id) == 0 || len(id) > maxRequestIDLen {
		return false
	}
	for i := range len(id) {
		if c := id[i]; c < 0x20 || c > 0x7E {
			return false
		}
	}
	return true
}

// RequestIDFrom returns the request ID RequestID put in ctx, or "" if none.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// fieldsKey is the context key Log stores its annotation container under.
type fieldsKey struct{}

// fields collects the key/value pairs inner handlers Annotate. The mutex
// covers an inner handler that annotates from a goroutine of its own.
type fields struct {
	mu    sync.Mutex
	attrs []any
}

// Log writes one line per request on log when the request ends: method, the
// route pattern chi matched ("unmatched" when none did), status, duration_ms,
// request_id, and whatever inner handlers Annotate, in the order they did.
// The line is written from a defer, so a panic passing through still logs.
func Log(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			f := new(fields)
			ctx := context.WithValue(r.Context(), fieldsKey{}, f)
			rec := &statusRecorder{ResponseWriter: w}

			defer func() {
				// Nothing written means a panic is on its way out to Recover,
				// which answers 500.
				status := cmp.Or(rec.status, http.StatusInternalServerError)
				// RoutePattern is safe on a nil *chi.Context.
				route := cmp.Or(chi.RouteContext(r.Context()).RoutePattern(), unmatchedRoute)
				f.mu.Lock()
				extra := f.attrs
				f.mu.Unlock()
				args := append([]any{
					"method", r.Method,
					"route", route,
					"status", status,
					"duration_ms", float64(time.Since(start).Microseconds()) / 1000,
					"request_id", RequestIDFrom(ctx),
				}, extra...)
				log.InfoContext(ctx, "request", args...)
			}()

			next.ServeHTTP(rec, r.WithContext(ctx))
		})
	}
}

// Annotate adds key=value to the access log line of the request ctx belongs
// to. Without a Log middleware around it, it does nothing.
func Annotate(ctx context.Context, key string, value any) {
	f, ok := ctx.Value(fieldsKey{}).(*fields)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attrs = append(f.attrs, key, value)
}

// statusRecorder remembers the status a handler sent. Unwrap lets
// http.ResponseController reach the writer underneath.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	// Only the first status is the one net/http actually sends.
	s.status = cmp.Or(s.status, code)
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.status = cmp.Or(s.status, http.StatusOK)
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Timeout gives later handlers a context with a deadline d from now. It never
// writes a response itself.
func Timeout(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
