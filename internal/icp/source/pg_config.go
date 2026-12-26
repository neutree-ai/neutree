package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"time"

	"github.com/lib/pq"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type PGConfigSource struct {
	DSN          string
	Base         StaticConfigSource
	PollInterval time.Duration
	OnReject     func()
}

func (PGConfigSource) Name() string { return "postgres" }

func (s PGConfigSource) Run(ctx context.Context, emit event.Emit) error {
	base, err := s.Base.load()
	if err != nil {
		return err
	}

	if len(base.Routes) != 0 || len(base.Policies) != 0 {
		return errors.New("static routes or policies cannot be combined with pg-dsn")
	}

	connector, err := pq.NewConnector(s.DSN)
	if err != nil {
		return err
	}

	db := sql.OpenDB(connector)
	defer db.Close()

	db.SetMaxOpenConns(1)

	interval := s.PollInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var prevRaw map[configKey]string
	var prevGood state.ConfigSnapshot

	for {
		raw, err := readEntries(ctx, db)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			slog.Error("reading gateway configuration", "error", err)
		} else if prevRaw == nil || !maps.Equal(prevRaw, raw) {
			next := s.snapshot(base.Kong, raw, prevRaw, prevGood)

			if err := emit(ctx, state.ConfigReplaceEvent(next)); err == nil {
				prevRaw, prevGood = raw, next
			} else if prevRaw == nil {
				return err
			} else {
				slog.Error("publishing gateway configuration", "error", err)
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Only a complete result can establish that a missing entry was deleted.
func readEntries(ctx context.Context, db *sql.DB) (map[configKey]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	rows, err := db.QueryContext(ctx, "SELECT resource, key, payload FROM neutree_gateway.config_entries WHERE resource IN ('route', 'policy')")
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	raw := make(map[configKey]string)

	for rows.Next() {
		var k configKey
		var payload string

		if err := rows.Scan(&k.resource, &k.key, &payload); err != nil {
			return nil, err
		}

		raw[k] = payload
	}

	return raw, rows.Err()
}

const policyResource = "policy"

type configKey struct {
	resource, key string
}

func (s PGConfigSource) snapshot(kong string, raw, prevRaw map[configKey]string, prevGood state.ConfigSnapshot) state.ConfigSnapshot {
	next := state.ConfigSnapshot{Kong: kong, Routes: make(map[string]state.Route), Policies: make(map[string]state.PolicyChain)}

	for k, payload := range raw {
		if prevRaw[k] != payload {
			if err := foldEntry(&next, k, payload); err == nil {
				continue
			}

			// A policy may contain credentials. Never log the payload or decoder errors.
			slog.Error("rejecting invalid gateway configuration", "resource", k.resource, "key", k.key)

			if k.resource == policyResource && s.OnReject != nil {
				s.OnReject()
			}
		}

		// Unchanged or rejected entries retain their last valid value. Absent keys disappear.
		if k.resource == policyResource {
			if old, ok := prevGood.Policies[k.key]; ok {
				next.Policies[k.key] = old
			}
		} else if old, ok := prevGood.Routes[k.key]; ok {
			next.Routes[k.key] = old
		}
	}

	return next
}

func foldEntry(next *state.ConfigSnapshot, k configKey, payload string) error {
	if k.resource == policyResource {
		var chain state.PolicyChain
		if err := json.Unmarshal([]byte(payload), &chain); err != nil {
			return err
		}

		return next.Fold(state.PolicyUpsertEvent(k.key, chain))
	}

	var route state.Route
	if err := json.Unmarshal([]byte(payload), &route); err != nil {
		return err
	}

	return next.Fold(state.RouteUpsertEvent(k.key, route))
}
