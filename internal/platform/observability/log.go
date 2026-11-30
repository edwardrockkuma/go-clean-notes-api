// Package observability holds the service's cross-cutting telemetry: the
// slog logger that correlates log lines with traces, the OpenTelemetry tracer
// and meter providers, the business metrics, and the middleware that names
// HTTP spans and metrics after the chi route template.
package observability

import (
	"context"
	"io"
	"log/slog"

	"go.opentelemetry.io/otel/trace"
)

// NewLogger returns a JSON logger writing to w that adds trace_id and span_id
// from the context's span, and leaves both out when there is none.
func NewLogger(w io.Writer) *slog.Logger {
	return slog.New(traceHandler{Handler: slog.NewJSONHandler(w, nil)})
}

// traceHandler adds the context's trace_id and span_id to every record before
// handing it to the wrapped handler. Enabled is the wrapped handler's.
//
// A logger derived with WithGroup puts the two fields inside that group;
// nothing in the repository uses WithGroup.
type traceHandler struct {
	slog.Handler
}

// Handle reads the span the same way httpx.WriteProblem does.
func (h traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs keeps the wrapper, so a logger derived with With still adds the
// trace fields.
func (h traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceHandler{Handler: h.Handler.WithAttrs(attrs)}
}

// WithGroup keeps the wrapper, for the same reason as WithAttrs.
func (h traceHandler) WithGroup(name string) slog.Handler {
	return traceHandler{Handler: h.Handler.WithGroup(name)}
}
