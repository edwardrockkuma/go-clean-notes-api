// Package db opens the PostgreSQL connection pool and applies the schema
// migrations embedded from migrations/.
package db

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// migrationFiles is the goose migrations, compiled into the binary. go:embed
// can only bind to a package-level variable; it is read-only data, not
// wiring.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// Open returns a connection pool for url with the OpenTelemetry tracer
// attached. The tracer reads the global provider, which Task 7 sets; until
// then its spans go nowhere.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.ConnConfig.Tracer = otelpgx.NewTracer()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create connection pool: %w", err)
	}
	return pool, nil
}

// Migrate applies every pending migration to the database behind pool.
func Migrate(ctx context.Context, pool *pgxpool.Pool) (err error) {
	// goose looks for *.sql at the root of the FS it is given, so hand it the
	// migrations directory rather than the embed root.
	fsys, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return fmt.Errorf("open embedded migrations: %w", err)
	}
	// Closing this *sql.DB does not close pool: the pool connector has no
	// Close of its own.
	sqlDB := stdlib.OpenDBFromPool(pool)
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, fsys)
	if err != nil {
		return errors.Join(fmt.Errorf("create migration provider: %w", err), sqlDB.Close())
	}
	defer func() { err = errors.Join(err, provider.Close()) }()
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}
