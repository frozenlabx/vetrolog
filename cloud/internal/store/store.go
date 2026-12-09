// Package store is the API's Postgres access (Neon in production).
//
// Neon's free tier is limited by compute hours, and the database only sleeps
// when nobody is connected. So the pool keeps no idle connections, nothing
// pings the database on a timer, and health checks never touch it.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Open creates a pool for url. It does not connect until first used.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL: %w", err)
	}
	// Neon's pooled endpoint is PgBouncer in transaction mode: no prepared
	// statements or other session state across transactions.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	cfg.MaxConns = 10
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = time.Minute // let Neon scale to zero
	cfg.MaxConnLifetime = 30 * time.Minute
	// A sleeping Neon database takes a moment to wake up.
	cfg.ConnConfig.ConnectTimeout = 15 * time.Second
	return pgxpool.NewWithConfig(ctx, cfg)
}
