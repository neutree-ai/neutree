package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type PGQuotaSource struct {
	DB       *sql.DB
	Store    *state.Store
	Changed  <-chan struct{}
	Interval time.Duration
}

func (PGQuotaSource) Name() string { return "quota ledger" }

func (s PGQuotaSource) Run(ctx context.Context, emit event.Emit) error {
	interval := s.Interval
	if interval <= 0 {
		interval = 2 * time.Second
	}

	tick := time.NewTicker(interval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.Changed:
		case <-tick.C:
		}

		snapshot, err := s.Snapshot(ctx)

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if err != nil {
			slog.Warn("quota refresh failed, keeping last balances", "error", err)
			continue
		}

		if err := emit(ctx, snapshot); err != nil {
			return err
		}
	}
}

// Snapshot bounds both the initial read before listening and subsequent refreshes.
func (s PGQuotaSource) Snapshot(ctx context.Context) (event.Event, error) {
	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	levels, err := s.read(read, s.Store.Config())
	if err != nil {
		return event.Event{}, err
	}

	return state.QuotaSnapshotEvent(levels), nil
}

// Read own and pool separately: get_api_key_remaining folds them with LEAST,
// which loses the shared owner identity needed for local debits.
const readQuotaSQL = `SELECT b.key_id, b.owner_id, b.model, b.type, b.endpoint,
 CASE WHEN b.owner_id IS NULL THEN api.api_key_own_remaining(b.key_id::uuid,b.model,b.type,b.endpoint)
 ELSE (SELECT min(p.token_limit-p.used) FROM api.user_group_token_pools(b.owner_id::uuid) p) END
 FROM jsonb_to_recordset($1::jsonb) AS b(key_id text,owner_id text,model text,type text,endpoint text)`

func (s PGQuotaSource) read(ctx context.Context, cfg *state.ConfigSnapshot) (map[state.QuotaBucket]int64, error) {
	var buckets []state.QuotaBucket
	seen := map[state.QuotaBucket]bool{}

	for _, k := range cfg.APIKeys {
		if k.Disabled || !k.CanInvoke {
			continue
		}

		for b := range k.QuotaBuckets() {
			if !seen[b] {
				seen[b] = true

				buckets = append(buckets, b)
			}
		}
	}

	if len(buckets) == 0 {
		return nil, nil
	}

	input, err := json.Marshal(buckets)
	if err != nil {
		return nil, err
	}

	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}

	defer tx.Rollback() //nolint:errcheck

	if _, err = tx.ExecContext(ctx, "SET LOCAL request.jwt.claim.role = 'service_role'"); err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx, readQuotaSQL, string(input))
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	levels := make(map[state.QuotaBucket]int64, len(buckets))

	for rows.Next() {
		var key, owner, model, kind, ep sql.NullString

		var level sql.NullInt64
		if err := rows.Scan(&key, &owner, &model, &kind, &ep, &level); err != nil {
			return nil, err
		}

		if level.Valid {
			levels[state.QuotaBucket{KeyID: key.String, OwnerID: owner.String, Model: model.String, Type: kind.String, Endpoint: ep.String}] = level.Int64
		}
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return levels, nil
}
