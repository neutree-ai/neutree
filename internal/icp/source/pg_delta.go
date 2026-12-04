package source

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"time"

	"github.com/lib/pq"

	"github.com/neutree-ai/neutree/internal/icp/delta"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type PGDeltaSource struct {
	DSN  string
	Base StaticConfigSource
	// Ready closes after the dispatcher publishes the initial snapshot.
	Ready        <-chan struct{}
	PollInterval time.Duration
}

func (PGDeltaSource) Name() string { return "postgres" }

func (s PGDeltaSource) Run(ctx context.Context, emit event.Emit) error {
	base, err := s.Base.load()
	if err != nil {
		return err
	}

	db, err := sql.Open("postgres", s.DSN)
	if err != nil {
		return err
	}

	defer db.Close()

	interval := s.PollInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}

	rev, err := s.publishSnapshot(ctx, db, base, interval, emit)
	if err != nil {
		return err
	}

	return s.follow(ctx, db, rev, interval, emit)
}

func (s PGDeltaSource) publishSnapshot(ctx context.Context, db *sql.DB, base state.ConfigSnapshot, interval time.Duration, emit event.Emit) (int64, error) {
	for {
		initial, err := readSnapshot(ctx, db, base)
		if err == nil {
			if err := emit(ctx, initial); err != nil {
				return 0, err
			}
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-s.Ready:
				return initial.Rev, nil
			}
		}

		slog.Error("reading gateway configuration snapshot", "error", err)
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(interval):
		}
	}
}

func readSnapshot(ctx context.Context, db *sql.DB, base state.ConfigSnapshot) (event.Event, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return event.Event{}, err
	}

	defer tx.Rollback() //nolint:errcheck

	var rev int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(rev),0) FROM neutree_gateway.config_deltas").Scan(&rev); err != nil {
		return event.Event{}, err
	}

	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT ON (lane,key) rev,lane,kind,key,payload
 FROM neutree_gateway.config_deltas ORDER BY lane,key,rev DESC`)
	if err != nil {
		return event.Event{}, err
	}

	defer rows.Close()

	cfg := base
	cfg.APIKeys = maps.Clone(base.APIKeys)
	cfg.Routes = maps.Clone(base.Routes)
	cfg.Quotas = maps.Clone(base.Quotas)

	for rows.Next() {
		r, err := scanDelta(rows)
		if err != nil {
			return event.Event{}, err
		}

		e, err := r.Event()
		if err != nil {
			return event.Event{}, fmt.Errorf("delta %d: %w", r.Rev, err)
		}

		switch v := e.Value.(type) {
		case state.Route:
			if cfg.Routes == nil {
				cfg.Routes = make(map[string]state.Route)
			}

			cfg.Routes[e.Key] = v
		case int64:
			if cfg.Quotas == nil {
				cfg.Quotas = make(map[string]int64)
			}

			cfg.Quotas[e.Key] = v
		case state.APIKey:
			if cfg.APIKeys == nil {
				cfg.APIKeys = make(map[string]state.APIKey)
			}

			cfg.APIKeys[e.Key] = v
		case nil:
			if e.Kind == state.APIKeyDelete {
				delete(cfg.APIKeys, e.Key)
			} else {
				delete(cfg.Routes, e.Key)
			}
		}
	}

	if err := rows.Err(); err != nil {
		return event.Event{}, err
	}

	if err := tx.Commit(); err != nil {
		return event.Event{}, err
	}

	snapshot := state.ConfigReplaceEvent(cfg)
	snapshot.Rev = rev

	return snapshot, nil
}

func scanDelta(rows *sql.Rows) (delta.Record, error) {
	var r delta.Record
	var payload []byte

	err := rows.Scan(&r.Rev, &r.Lane, &r.Kind, &r.Key, &payload)
	r.Payload = payload

	return r, err
}

// lib/pq opens and reconnects the LISTEN socket asynchronously. Tie even an
// in-progress dial/handshake to the source lifetime.
type listenerDialer struct{ ctx context.Context }

func (d listenerDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialTimeout(network, addr, 0)
}

func (d listenerDialer) DialTimeout(network, addr string, timeout time.Duration) (net.Conn, error) {
	dialer := net.Dialer{Timeout: timeout}

	conn, err := dialer.DialContext(d.ctx, network, addr)
	if err != nil {
		return nil, err
	}

	stop := context.AfterFunc(d.ctx, func() { _ = conn.Close() })

	return &listenerConn{Conn: conn, stop: stop}, nil
}

type listenerConn struct {
	net.Conn
	stop func() bool
}

func (c *listenerConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (s PGDeltaSource) follow(ctx context.Context, db *sql.DB, rev int64, interval time.Duration, emit event.Emit) error {
	l := pq.NewDialListener(listenerDialer{ctx}, s.DSN, 250*time.Millisecond, 3*time.Second, nil)
	// Listen can wait for a connection. Poll the log even during that wait.
	listened := make(chan error, 1)
	go func() { listened <- l.Listen(delta.Channel) }()

	defer func() {
		_ = l.Close()

		for range l.Notify {
		} // allow pending sends in lib/pq to finish
	}()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if err := catchUp(ctx, db, &rev, emit); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			slog.Error("catching up gateway configuration", "after_rev", rev, "error", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}

			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-listened:
			if err != nil {
				slog.Error("listening for gateway configuration", "error", err)
			}
		case <-l.Notify: // includes a nil wake-up after reconnection
		case <-ticker.C:
		}
	}
}

const deltaPageSize = 128

func catchUp(ctx context.Context, db *sql.DB, rev *int64, emit event.Emit) error {
	for {
		rows, err := db.QueryContext(ctx, `SELECT rev,lane,kind,key,payload FROM neutree_gateway.config_deltas
 WHERE rev>$1 ORDER BY rev ASC LIMIT $2`, *rev, deltaPageSize)
		if err != nil {
			return err
		}

		n, err := emitPage(ctx, rows, rev, emit)
		if err != nil || n < deltaPageSize {
			return err
		}
	}
}

func emitPage(ctx context.Context, rows *sql.Rows, rev *int64, emit event.Emit) (int, error) {
	defer rows.Close()
	var n int

	for rows.Next() {
		r, err := scanDelta(rows)
		if err != nil {
			return n, err
		}

		e, err := r.Event()
		if err != nil {
			slog.Error("skipping invalid configuration delta", "rev", r.Rev, "lane", r.Lane, "kind", r.Kind, "key", r.Key, "error", err)
		} else if err := emit(ctx, e); err != nil {
			return n, err
		}

		*rev = r.Rev
		n++
	}

	return n, rows.Err()
}
