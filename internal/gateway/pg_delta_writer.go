package gateway

import (
	"context"
	"database/sql"

	_ "github.com/lib/pq"

	"github.com/neutree-ai/neutree/internal/icp/delta"
	"github.com/neutree-ai/neutree/internal/icp/event"
)

type PGDeltaWriter struct{ db *sql.DB }

func NewPGDeltaWriter(dsn string) (*PGDeltaWriter, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	// Queue controller workers locally while waiting for the shared writer lock.
	db.SetMaxOpenConns(1)

	return &PGDeltaWriter{db}, nil
}

func (w *PGDeltaWriter) Close() error { return w.db.Close() }

const appendDelta = `WITH latest AS (
 SELECT op, payload FROM neutree_gateway.config_deltas
 WHERE resource=$1 AND key=$2 ORDER BY rev DESC LIMIT 1
), ins AS (
 INSERT INTO neutree_gateway.config_deltas (resource,key,op,payload)
 SELECT $1,$2,$3,$4::jsonb WHERE NOT EXISTS (
  SELECT 1 FROM latest WHERE op=$3 AND payload IS NOT DISTINCT FROM $4::jsonb
 ) RETURNING rev
)
SELECT rev, pg_notify('` + delta.Channel + `', rev::text) FROM ins`

func (w *PGDeltaWriter) Append(ctx context.Context, events []event.Event) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}

	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}

	defer tx.Rollback() //nolint:errcheck

	// Serialize revision allocation through commit with the policy RPCs in
	// migration 157. Readers advance one cursor across both resources.
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext('"+delta.Channel+"'))"); err != nil {
		return 0, err
	}

	var last int64

	for _, e := range events {
		r, err := delta.FromEvent(e)
		if err != nil {
			return 0, err
		}
		var rev int64
		var notice any

		var payload any
		if r.Payload != nil {
			payload = string(r.Payload)
		}

		err = tx.QueryRowContext(ctx, appendDelta, r.Resource, r.Key, r.Op, payload).Scan(&rev, &notice)
		if err == sql.ErrNoRows {
			continue
		}

		if err != nil {
			return 0, err
		}

		last = rev
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	return last, nil
}
