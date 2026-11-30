// Acceptance tests for the HTTP middleware chain (backend-harness ticket
// GCN-6): Recover answers a panic with a 500 Problem Details and logs the
// value and stack; RequestID keeps a usable X-Request-Id and replaces an
// unusable one with a UUIDv7; Log writes one line per request carrying what
// inner handlers Annotate; Timeout only puts a deadline on the context.
//
// Each middleware is driven directly with httptest, except Log, which runs
// on a chi router so the route pattern it logs is the one chi matched. Log
// output goes to a bytes.Buffer through slog's JSON handler and is read back
// line by line; no assertion depends on the order lines were written in.
package httpx_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/go-chi/chi/v5"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/httpx"
)

// newBufferLogger returns a JSON slog.Logger writing to the returned buffer.
// Requests in these tests are served synchronously on the test goroutine, so
// the buffer is never written and read at the same time.
func newBufferLogger() (*slog.Logger, *bytes.Buffer) {
	buf := new(bytes.Buffer)
	return slog.New(slog.NewJSONHandler(buf, nil)), buf
}

// logLines decodes every non-empty line of buf as a JSON object.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(buf.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v; line %q", err, line)
		}
		out = append(out, m)
	}
	return out
}

// accessLines returns the log lines that carry a "method" field: the lines
// Log writes, and nothing else these tests produce.
func accessLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range logLines(t, buf) {
		if _, ok := l["method"]; ok {
			out = append(out, l)
		}
	}
	return out
}

// serve runs h on req and turns a panic that escapes h into a test failure,
// so a missing Recover fails an assertion instead of killing the test binary.
func serve(t *testing.T, h http.Handler, req *http.Request) (rec *httptest.ResponseRecorder) {
	t.Helper()
	rec = httptest.NewRecorder()
	defer func() {
		if v := recover(); v != nil {
			t.Fatalf("panic escaped the middleware: %v", v)
		}
	}()
	h.ServeHTTP(rec, req)
	return rec
}

// isUUIDv7 reports whether s is a UUID string whose version nibble is 7.
func isUUIDv7(s string) bool {
	u, err := uuid.Parse(s)
	if err != nil {
		return false
	}
	return u[6]>>4 == 7
}

func TestRecover(t *testing.T) {
	t.Run("panic becomes a 500 problem and one log line", func(t *testing.T) {
		const panicValue = "boom-7f3a-sentinel"
		logger, buf := newBufferLogger()
		h := httpx.Recover(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(panicValue)
		}))

		rec := serve(t, h, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes", nil))

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status %d, want 500; body %q", rec.Code, rec.Body.String())
		}
		if got := rec.Result().Header.Get("Content-Type"); got != "application/problem+json" {
			t.Errorf("Content-Type %q, want application/problem+json", got)
		}
		got := decodeProblem(t, rec)
		if got["status"] != float64(http.StatusInternalServerError) {
			t.Errorf("status field %v, want 500", got["status"])
		}
		if got["detail"] != "internal error" {
			t.Errorf("detail %v, want %q", got["detail"], "internal error")
		}
		// The client never sees the panic value or a stack.
		if body := rec.Body.String(); strings.Contains(body, panicValue) || strings.Contains(body, "goroutine ") {
			t.Errorf("response body leaks the panic value or a stack: %q", body)
		}

		var found bool
		for _, l := range logLines(t, buf) {
			pv, _ := l["panic"].(string)
			if !strings.Contains(pv, panicValue) {
				continue
			}
			found = true
			if l["level"] != "ERROR" {
				t.Errorf("panic line level %v, want ERROR", l["level"])
			}
			stack, _ := l["stack"].(string)
			if !strings.Contains(stack, "goroutine ") {
				t.Errorf("panic line stack %q does not look like a goroutine stack", stack)
			}
		}
		if !found {
			t.Errorf("no log line has a panic field containing %q; log:\n%s", panicValue, buf.String())
		}
	})

	t.Run("http.ErrAbortHandler is re-panicked, not logged", func(t *testing.T) {
		logger, buf := newBufferLogger()
		h := httpx.Recover(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}))

		var repanicked any
		func() {
			defer func() { repanicked = recover() }()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes", nil))
		}()

		if err, ok := repanicked.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Errorf("recovered %v, want http.ErrAbortHandler re-panicked", repanicked)
		}
		for _, l := range logLines(t, buf) {
			if _, ok := l["stack"]; ok {
				t.Errorf("ErrAbortHandler was logged with a stack: %v", l)
			}
		}
	})
}

func TestRequestID(t *testing.T) {
	// handler records the ID the inner handler sees in its context.
	newHandler := func(seen *string) http.Handler {
		return httpx.RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			*seen = httpx.RequestIDFrom(r.Context())
		}))
	}
	request := func(t *testing.T, value string, set bool) *http.Request {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes", nil)
		if set {
			// Set the map directly so control characters reach the
			// middleware as they would from a raw client.
			req.Header["X-Request-Id"] = []string{value}
		}
		return req
	}

	t.Run("absent: a fresh UUIDv7 in the header and the context", func(t *testing.T) {
		var seen string
		rec := serve(t, newHandler(&seen), request(t, "", false))
		got := rec.Result().Header.Get("X-Request-Id")
		if !isUUIDv7(got) {
			t.Fatalf("X-Request-Id %q is not a UUIDv7", got)
		}
		if seen != got {
			t.Errorf("context request ID %q, response header %q; want the same", seen, got)
		}

		var seen2 string
		rec2 := serve(t, newHandler(&seen2), request(t, "", false))
		if got2 := rec2.Result().Header.Get("X-Request-Id"); got2 == got {
			t.Errorf("two requests without an ID both got %q", got)
		}
	})

	kept := []struct{ name, value string }{
		{"ordinary token", "req-abc_123.XYZ"},
		{"exactly 64 characters", strings.Repeat("a", 64)},
		{"printable ASCII with a space", "trace 42 ~!"},
	}
	for _, c := range kept {
		t.Run("kept: "+c.name, func(t *testing.T) {
			var seen string
			rec := serve(t, newHandler(&seen), request(t, c.value, true))
			if got := rec.Result().Header.Get("X-Request-Id"); got != c.value {
				t.Errorf("X-Request-Id %q, want %q kept", got, c.value)
			}
			if seen != c.value {
				t.Errorf("context request ID %q, want %q", seen, c.value)
			}
		})
	}

	replaced := []struct{ name, value string }{
		{"empty", ""},
		{"65 characters", strings.Repeat("b", 65)},
		{"200 characters", strings.Repeat("c", 200)},
		{"control character", "abc\x01def"},
		{"DEL", "abc\x7fdef"},
		{"non-ASCII", "café-42"},
	}
	for _, c := range replaced {
		t.Run("replaced: "+c.name, func(t *testing.T) {
			var seen string
			rec := serve(t, newHandler(&seen), request(t, c.value, true))
			got := rec.Result().Header.Get("X-Request-Id")
			if got == c.value {
				t.Fatalf("X-Request-Id %q was kept, want it replaced", got)
			}
			if !isUUIDv7(got) {
				t.Errorf("replacement X-Request-Id %q is not a UUIDv7", got)
			}
			if seen != got {
				t.Errorf("context request ID %q, response header %q; want the same", seen, got)
			}
		})
	}
}

func TestLog_IncludesAnnotatedUser(t *testing.T) {
	// newRouter mounts RequestID and Log the way internal/server does, in
	// front of three routes.
	newRouter := func(logger *slog.Logger) http.Handler {
		r := chi.NewRouter()
		r.Use(httpx.RequestID, httpx.Log(logger))
		r.Get("/items/{id}", func(w http.ResponseWriter, r *http.Request) {
			httpx.Annotate(r.Context(), "user_id", "alice-sub")
			w.WriteHeader(http.StatusCreated)
		})
		r.Get("/plain", func(w http.ResponseWriter, _ *http.Request) {
			// Write without WriteHeader: the status is an implicit 200.
			_, _ = w.Write([]byte("ok"))
		})
		return r
	}

	t.Run("one line with the six fields", func(t *testing.T) {
		logger, buf := newBufferLogger()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/items/42", nil)
		req.Header.Set("X-Request-Id", "rid-log-1")
		serve(t, newRouter(logger), req)

		lines := accessLines(t, buf)
		if len(lines) != 1 {
			t.Fatalf("%d access log lines, want 1; log:\n%s", len(lines), buf.String())
		}
		l := lines[0]
		want := map[string]any{
			"method":     "GET",
			"route":      "/items/{id}",
			"status":     float64(http.StatusCreated),
			"request_id": "rid-log-1",
			"user_id":    "alice-sub",
		}
		for k, v := range want {
			if l[k] != v {
				t.Errorf("%s = %v, want %v", k, l[k], v)
			}
		}
		if d, ok := l["duration_ms"].(float64); !ok || d < 0 {
			t.Errorf("duration_ms = %v, want a non-negative number", l["duration_ms"])
		}
	})

	t.Run("implicit 200 and no user", func(t *testing.T) {
		logger, buf := newBufferLogger()
		serve(t, newRouter(logger), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/plain", nil))

		lines := accessLines(t, buf)
		if len(lines) != 1 {
			t.Fatalf("%d access log lines, want 1; log:\n%s", len(lines), buf.String())
		}
		if lines[0]["status"] != float64(http.StatusOK) {
			t.Errorf("status = %v, want 200", lines[0]["status"])
		}
		if lines[0]["route"] != "/plain" {
			t.Errorf("route = %v, want /plain", lines[0]["route"])
		}
		if v, ok := lines[0]["user_id"]; ok {
			t.Errorf("user_id = %v on a request nobody annotated, want it absent", v)
		}
	})

	t.Run("unmatched route", func(t *testing.T) {
		logger, buf := newBufferLogger()
		serve(t, newRouter(logger), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/nope/123", nil))

		lines := accessLines(t, buf)
		if len(lines) != 1 {
			t.Fatalf("%d access log lines, want 1; log:\n%s", len(lines), buf.String())
		}
		if lines[0]["route"] != "unmatched" {
			t.Errorf("route = %v, want unmatched (never the raw path)", lines[0]["route"])
		}
		if lines[0]["status"] != float64(http.StatusNotFound) {
			t.Errorf("status = %v, want 404", lines[0]["status"])
		}
	})

	t.Run("Annotate outside Log does nothing and does not panic", func(t *testing.T) {
		defer func() {
			if v := recover(); v != nil {
				t.Fatalf("Annotate without Log panicked: %v", v)
			}
		}()
		httpx.Annotate(t.Context(), "user_id", "nobody")
	})
}

func TestTimeout(t *testing.T) {
	t.Run("next sees a deadline d from now", func(t *testing.T) {
		var (
			deadline time.Time
			ok       bool
		)
		h := httpx.Timeout(time.Hour)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			deadline, ok = r.Context().Deadline()
		}))

		before := time.Now()
		serve(t, h, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes", nil))
		after := time.Now()

		if !ok {
			t.Fatal("the next handler's context has no deadline")
		}
		if deadline.Before(before.Add(time.Hour)) || deadline.After(after.Add(time.Hour)) {
			t.Errorf("deadline %v, want between %v and %v", deadline, before.Add(time.Hour), after.Add(time.Hour))
		}
	})

	t.Run("an expired deadline writes no response of its own", func(t *testing.T) {
		var ctxErr error
		h := httpx.Timeout(time.Nanosecond)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if _, ok := ctx.Deadline(); !ok {
				t.Error("the next handler's context has no deadline")
				return
			}
			select {
			case <-ctx.Done():
				ctxErr = ctx.Err()
			case <-time.After(5 * time.Second):
				t.Error("a 1ns deadline did not expire within 5s")
			}
			// Return without writing anything.
		}))

		rec := serve(t, h, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes", nil))

		if !errors.Is(ctxErr, context.DeadlineExceeded) {
			t.Errorf("context error %v, want context.DeadlineExceeded", ctxErr)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("Timeout wrote a body %q; it must not write a response", rec.Body.String())
		}
		if ct := rec.Result().Header.Get("Content-Type"); ct != "" {
			t.Errorf("Timeout set Content-Type %q; it must not write a response", ct)
		}
		if rec.Code != http.StatusOK {
			// httptest's recorder reports 200 when WriteHeader was never called.
			t.Errorf("status %d; Timeout must not call WriteHeader", rec.Code)
		}
	})
}
