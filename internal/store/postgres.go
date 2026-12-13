// Package store keeps the inverter history in PostgreSQL.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rct-collector/internal/logger"
)

//go:embed schema.sql
var schema string

// Postgres stores history in the history table; see schema.sql.
type Postgres struct{ pool *pgxpool.Pool }

// Open connects to PostgreSQL and applies the schema.
func Open(ctx context.Context, dsn string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) Close() { p.pool.Close() }

// Upsert writes entries, overwriting existing values at the same time.
func (p *Postgres) Upsert(ctx context.Context, s logger.Series, entries []logger.Entry) error {
	if len(entries) == 0 {
		return nil
	}
	times := make([]time.Time, len(entries))
	values := make([]float64, len(entries))
	for i, e := range entries {
		times[i] = e.Time
		values[i] = float32ToFloat64(e.Value)
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO history (resolution, quantity, ts, value)
		SELECT $1, $2, t, v FROM unnest($3::timestamptz[], $4::float8[]) AS u(t, v)
		ON CONFLICT (resolution, quantity, ts) DO UPDATE SET value = EXCLUDED.value
		WHERE history.value IS DISTINCT FROM EXCLUDED.value`,
		string(s.Resolution), s.Quantity, times, values)
	return err
}

// Latest returns the newest stored time of the series.
func (p *Postgres) Latest(ctx context.Context, s logger.Series) (time.Time, bool, error) {
	var t *time.Time
	err := p.pool.QueryRow(ctx,
		`SELECT max(ts) FROM history WHERE resolution = $1 AND quantity = $2`,
		string(s.Resolution), s.Quantity).Scan(&t)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, err
	}
	if t == nil {
		return time.Time{}, false, nil
	}
	return t.UTC(), true, nil
}

// float32ToFloat64 keeps the shortest decimal form of the float32 (24613.271, not 24613.271484375).
func float32ToFloat64(v float32) float64 {
	f, err := strconv.ParseFloat(strconv.FormatFloat(float64(v), 'g', -1, 32), 64)
	if err != nil {
		return float64(v)
	}
	return f
}
