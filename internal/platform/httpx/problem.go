// Package httpx holds the HTTP plumbing shared across features: RFC 9457
// Problem Details output (this file) and, from Task 6, the middleware chain.
package httpx

import (
	"encoding/json/v2"
	"log/slog"
	"net/http"

	"go.opentelemetry.io/otel/trace"
)

// problem is the RFC 9457 body WriteProblem sends.
type problem struct {
	Type    string `json:"type"`
	Title   string `json:"title"`
	Status  int    `json:"status"`
	Detail  string `json:"detail"`
	TraceID string `json:"trace_id,omitempty"`
}

// WriteProblem writes an RFC 9457 Problem Details response: Content-Type
// application/problem+json, with type about:blank, title the standard text
// for status, status, detail, and trace_id when r's context carries a valid
// span. detail is shown to the client as is; never put SQL or a stack trace
// in it.
func WriteProblem(w http.ResponseWriter, r *http.Request, status int, detail string) {
	p := problem{
		Type:   "about:blank",
		Title:  http.StatusText(status),
		Status: status,
		Detail: detail,
	}
	if sc := trace.SpanContextFromContext(r.Context()); sc.IsValid() {
		p.TraceID = sc.TraceID().String()
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	if err := json.MarshalWrite(w, p); err != nil {
		// The status line is already sent; all that is left is to say so.
		slog.ErrorContext(r.Context(), "write problem details", "error", err, "status", status)
	}
}
