// Package dbtest starts a throwaway PostgreSQL for tests that need a real
// database.
package dbtest

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/edwardrockkuma/go-clean-notes-api/internal/platform/db"
)

// Image is the PostgreSQL image every store test runs against: an exact
// version, never a floating tag.
const Image = "postgres:18.6-alpine"

// New starts a fresh PostgreSQL container, applies the migrations and
// returns a pool connected to it. The pool and the container are removed
// when t finishes.
//
// It sets DOCKER_AUTH_CONFIG so testcontainers never reads
// ~/.docker/config.json (and never asks the keychain credential helper for
// every registry in it); that is why callers must not use t.Parallel.
func New(t *testing.T) *pgxpool.Pool {
	t.Helper()
	t.Setenv("DOCKER_AUTH_CONFIG", `{"auths":{}}`)
	ctx := t.Context()

	ctr, err := postgres.Run(ctx, Image, postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start postgres container: %v", err)
	}
	url, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("postgres connection string: %v", err)
	}
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return pool
}
