package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/httpx"
)

// readyzPingTimeout bounds how long /readyz waits for the database.
const readyzPingTimeout = 2 * time.Second

// healthz answers GET /healthz: the process is up.
func healthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// readyz answers GET /readyz: 200 when db answers a ping within
// readyzPingTimeout, otherwise a 503 problem. Why the ping failed goes to log
// only; the client gets a fixed detail.
func readyz(db Pinger, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyzPingTimeout)
		defer cancel()
		if err := db.Ping(ctx); err != nil {
			log.ErrorContext(r.Context(), "readiness ping failed", "error", err)
			httpx.WriteProblem(w, r, http.StatusServiceUnavailable, "database unavailable")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}
}
