package observability

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/auth"
)

// Metrics counts the business events: notes created, share requests that
// succeeded, and refused tokens by auth.Reason. It satisfies note.Metrics, and
// its AuthFailed method value fits server.Deps.OnAuthFail.
type Metrics struct {
	created      metric.Int64Counter
	shares       metric.Int64Counter
	authFailures metric.Int64Counter
}

// NewMetrics creates the counters notes_created_total, notes_shares_total and
// notes_auth_failures_total{reason} on meter.
//
// The instrument names carry _total because a ManualReader sees the OTel name
// as given; the Prometheus exporter strips a trailing total before adding its
// own, so /metrics shows the same names, not _total_total. No unit is set, so
// no unit suffix is added either.
func NewMetrics(meter metric.Meter) (*Metrics, error) {
	created, errCreated := meter.Int64Counter("notes_created_total",
		metric.WithDescription("Notes created."))
	shares, errShares := meter.Int64Counter("notes_shares_total",
		metric.WithDescription("Share requests that succeeded, idempotent repeats included."))
	authFailures, errAuth := meter.Int64Counter("notes_auth_failures_total",
		metric.WithDescription("Refused bearer tokens, by reason."))
	if err := errors.Join(errCreated, errShares, errAuth); err != nil {
		return nil, err
	}
	return &Metrics{created: created, shares: shares, authFailures: authFailures}, nil
}

// NoteCreated counts one created note. It carries no attributes; ctx is
// passed on so a sampled span can become the sample's exemplar.
func (m *Metrics) NoteCreated(ctx context.Context) {
	m.created.Add(ctx, 1)
}

// NoteShared counts one successful share request, with no attributes.
func (m *Metrics) NoteShared(ctx context.Context) {
	m.shares.Add(ctx, 1)
}

// AuthFailed counts one refused token under its reason, the only label. The
// label's values are auth.Reason's constants, so whoever sends the token
// cannot add new ones.
func (m *Metrics) AuthFailed(ctx context.Context, reason auth.Reason) {
	m.authFailures.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", string(reason))))
}
