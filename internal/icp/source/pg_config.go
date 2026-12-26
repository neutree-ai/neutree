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
}

func (PGConfigSource) Name() string { return "postgres" }

func (s PGConfigSource) Run(ctx context.Context, emit event.Emit) error {
	base, err := s.Base.load()
	if err != nil {
		return err
	}

	if len(base.Routes) != 0 {
		return errors.New("static routes cannot be combined with pg-dsn")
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

	var prevRaw map[string]string
	var prevGood state.ConfigSnapshot

	for {
		raw, err := readRoutes(ctx, db)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			slog.Error("reading gateway configuration", "error", err)
		} else if prevRaw == nil || !maps.Equal(prevRaw, raw) {
			next := routeSnapshot(base.Kong, raw, prevRaw, prevGood)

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

// Only a complete result can establish that a missing route was deleted.
func readRoutes(ctx context.Context, db *sql.DB) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	rows, err := db.QueryContext(ctx, "SELECT key, payload FROM neutree_gateway.config_entries WHERE resource = 'route'")
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	raw := make(map[string]string)

	for rows.Next() {
		var key, payload string

		if err := rows.Scan(&key, &payload); err != nil {
			return nil, err
		}

		raw[key] = payload
	}

	return raw, rows.Err()
}

func routeSnapshot(kong string, raw, prevRaw map[string]string, prevGood state.ConfigSnapshot) state.ConfigSnapshot {
	next := state.ConfigSnapshot{Kong: kong, Routes: make(map[string]state.Route, len(raw))}

	for key, payload := range raw {
		var route state.Route
		err := json.Unmarshal([]byte(payload), &route)

		if err == nil {
			err = next.Fold(state.RouteUpsertEvent(key, route))
		}

		if err != nil {
			if prevRaw[key] != payload {
				slog.Error("rejecting invalid gateway route", "key", key)
			}

			if old, ok := prevGood.Routes[key]; ok {
				next.Routes[key] = old
			}
		}
	}

	return next
}
