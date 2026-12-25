package source

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/lib/pq"

	"github.com/neutree-ai/neutree/internal/icp/delta"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type PGDeltaSource struct {
	DSN          string
	Base         StaticConfigSource
	PollInterval time.Duration
	OnReject     func()
}

func (PGDeltaSource) Name() string { return "postgres" }

func (s PGDeltaSource) Run(ctx context.Context, emit event.Emit) error {
	base, err := s.Base.load()
	if err != nil {
		return err
	}

	if len(base.Policies) > 0 {
		return fmt.Errorf("static policies cannot be combined with pg-dsn")
	}

	db, err := sql.Open("postgres", s.DSN)
	if err != nil {
		return err
	}

	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(5 * time.Minute)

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
		if err != nil {
			slog.Error("reading gateway configuration snapshot", "error", err)
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(interval):
			}

			continue
		}

		return initial.Rev, emit(ctx, initial)
	}
}

func readSnapshot(ctx context.Context, db *sql.DB, base state.ConfigSnapshot) (event.Event, error) {
	queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	tx, err := db.BeginTx(queryCtx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return event.Event{}, err
	}

	defer tx.Rollback() //nolint:errcheck

	var rev int64
	if err := tx.QueryRowContext(queryCtx, "SELECT COALESCE(MAX(rev),0) FROM neutree_gateway.config_deltas").Scan(&rev); err != nil {
		return event.Event{}, err
	}

	rows, err := tx.QueryContext(queryCtx, `SELECT DISTINCT ON (resource, key) rev, resource, op, key, payload
 FROM neutree_gateway.config_deltas ORDER BY resource, key, rev DESC`)
	if err != nil {
		return event.Event{}, err
	}

	defer rows.Close()

	cfg := base.Clone()

	for rows.Next() {
		r, err := scanDelta(rows)
		if err != nil {
			return event.Event{}, err
		}

		e, err := r.Event()
		if err != nil {
			slog.Error("skipping invalid configuration delta", "rev", r.Rev, "resource", r.Resource, "op", r.Op, "key", r.Key, "error", err)

			if r.Resource == "route" {
				delete(cfg.Routes, r.Key)
			}

			continue
		}

		if err := cfg.Fold(e); err != nil {
			slog.Error("skipping invalid configuration delta", "rev", r.Rev, "resource", r.Resource, "op", r.Op, "key", r.Key, "error", err)

			if r.Resource == "route" {
				delete(cfg.Routes, r.Key)
			}

			continue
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

	err := rows.Scan(&r.Rev, &r.Resource, &r.Op, &r.Key, &payload)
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
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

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
	l := pq.NewDialListener(listenerDialer{ctx}, s.DSN, 250*time.Millisecond, 3*time.Second, func(eventType pq.ListenerEventType, err error) {
		if eventType == pq.ListenerEventDisconnected {
			slog.Error("gateway configuration listener disconnected", "error", err)
		}
	})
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
		if err := s.catchUp(ctx, db, &rev, emit); err != nil {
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

func (s PGDeltaSource) catchUp(ctx context.Context, db *sql.DB, rev *int64, emit event.Emit) error {
	for {
		queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		rows, err := db.QueryContext(queryCtx, `SELECT rev, resource, op, key, payload FROM neutree_gateway.config_deltas
 WHERE rev>$1 ORDER BY rev ASC LIMIT $2`, *rev, deltaPageSize)

		if err != nil {
			cancel()
			return err
		}

		n, err := s.emitPage(ctx, rows, rev, emit)

		cancel()

		if err != nil || n < deltaPageSize {
			return err
		}
	}
}

func (s PGDeltaSource) emitPage(ctx context.Context, rows *sql.Rows, rev *int64, emit event.Emit) (int, error) {
	defer rows.Close()
	var n int

	for rows.Next() {
		r, err := scanDelta(rows)
		if err != nil {
			return n, err
		}

		e, err := r.Event()
		if err != nil {
			if r.Resource == "policy" && s.OnReject != nil {
				s.OnReject()
			}

			slog.Error("skipping invalid configuration delta", "rev", r.Rev, "resource", r.Resource, "op", r.Op, "key", r.Key, "error", err)
		} else if err := emit(ctx, e); err != nil {
			return n, err
		}

		*rev = r.Rev
		n++
	}

	return n, rows.Err()
}
