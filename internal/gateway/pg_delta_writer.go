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
	// One leader, one writer connection: concurrent controller workers commit
	// in revision order, which lets readers advance a single high-water mark.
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

type deltaQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (w *PGDeltaWriter) Append(ctx context.Context, events []event.Event) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}
	var q deltaQueryer = w.db
	var tx *sql.Tx

	if len(events) > 1 {
		var err error

		tx, err = w.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}

		defer tx.Rollback() //nolint:errcheck
		q = tx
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

		err = q.QueryRowContext(ctx, appendDelta, r.Resource, r.Key, r.Op, payload).Scan(&rev, &notice)
		if err == sql.ErrNoRows {
			continue
		}

		if err != nil {
			return 0, err
		}

		last = rev
	}

	if tx != nil {
		if err := tx.Commit(); err != nil {
			return 0, err
		}
	}

	return last, nil
}
