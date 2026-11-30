// Acceptance test for RFC 9457 Problem Details output (backend-harness ticket
// GCN-5): the media type, the four standard fields, and trace_id taken from
// the request's span only when there is one.
//
// It lives in package httpx_test because it needs only what other packages
// see. A span context is put into the request by hand with the otel trace
// API, so no tracer provider or SDK is involved.
package httpx_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/httpx"
)

// decodeProblem reads the recorded body as a JSON object.
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body is not a JSON object: %v; body %q", err, rec.Body.String())
	}
	return got
}

func TestWriteProblem(t *testing.T) {
	cases := []struct {
		status    int
		wantTitle string
		detail    string
	}{
		{http.StatusBadRequest, "Bad Request", "title must be 1 to 200 characters"},
		{http.StatusNotFound, "Not Found", "note not found"},
		{http.StatusInternalServerError, "Internal Server Error", "internal error"},
	}
	for _, c := range cases {
		t.Run(c.wantTitle, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notes", nil)

			httpx.WriteProblem(rec, req, c.status, c.detail)

			if rec.Code != c.status {
				t.Errorf("status code %d, want %d", rec.Code, c.status)
			}
			// Result().Header is what was sent with the status line; a header
			// set after WriteHeader is not in it.
			if got := rec.Result().Header.Get("Content-Type"); got != "application/problem+json" {
				t.Errorf("Content-Type %q, want application/problem+json", got)
			}
			got := decodeProblem(t, rec)
			if got["type"] != "about:blank" {
				t.Errorf("type %v, want about:blank", got["type"])
			}
			if got["title"] != c.wantTitle {
				t.Errorf("title %v, want %q", got["title"], c.wantTitle)
			}
			// JSON numbers decode into any as float64.
			if got["status"] != float64(c.status) {
				t.Errorf("status field %v, want %d", got["status"], c.status)
			}
			if got["detail"] != c.detail {
				t.Errorf("detail %v, want %q", got["detail"], c.detail)
			}
			if v, ok := got["trace_id"]; ok {
				t.Errorf("trace_id %v present; the request has no span, so it must be omitted", v)
			}
		})
	}

	t.Run("trace_id from the request span", func(t *testing.T) {
		traceID := trace.TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36}
		sc := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    traceID,
			SpanID:     trace.SpanID{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7},
			TraceFlags: trace.FlagsSampled,
		})
		if !sc.IsValid() {
			t.Fatal("test setup: span context is not valid")
		}
		ctx := trace.ContextWithSpanContext(t.Context(), sc)
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/notes", nil)

		httpx.WriteProblem(rec, req, http.StatusInternalServerError, "internal error")

		got := decodeProblem(t, rec)
		if want := "4bf92f3577b34da6a3ce929d0e0e4736"; got["trace_id"] != want {
			t.Errorf("trace_id %v, want %s", got["trace_id"], want)
		}
		if got["status"] != float64(http.StatusInternalServerError) {
			t.Errorf("status field %v, want 500", got["status"])
		}
	})
}
