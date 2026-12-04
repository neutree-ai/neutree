package proxy

import (
	"context"
	"database/sql"
	"sync/atomic"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

type pgRateCounter struct {
	db    *sql.DB
	until atomic.Int64
}

func (s *Server) UseGlobalRateLimit(db *sql.DB) {
	s.admission.global = &pgRateCounter{db: db}
}

// Both windows use the database clock and the same keys as the Kong counter.
// A rejected second never increments the minute, including across instances.
const globalRateSQL = `WITH sec AS (
 INSERT INTO neutree_gateway.rate_limit_counters AS c(counter_key,window_start,hits)
 SELECT $1::text||':second',date_trunc('second',now()),1 WHERE $2::bigint>0
 ON CONFLICT(counter_key,window_start) DO UPDATE SET hits=c.hits+1 RETURNING hits
), minute AS (
 INSERT INTO neutree_gateway.rate_limit_counters AS c(counter_key,window_start,hits)
 SELECT $1::text||':minute',date_trunc('minute',now()),1
 WHERE $3::bigint>0 AND NOT EXISTS(SELECT FROM sec WHERE hits>$2)
 ON CONFLICT(counter_key,window_start) DO UPDATE SET hits=c.hits+1 RETURNING hits
)
SELECT CASE WHEN EXISTS(SELECT FROM sec WHERE hits>$2) THEN 1
 WHEN EXISTS(SELECT FROM minute WHERE hits>$3) THEN 60-floor(extract(second from now()))::int ELSE 0 END`

func (p *pgRateCounter) hit(ctx context.Context, k *state.APIKey) (int, bool) {
	if p == nil || time.Now().UnixNano() < p.until.Load() {
		return 0, false
	}

	read, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()

	var retry int
	if err := p.db.QueryRowContext(read, globalRateSQL, k.ID, k.RPS, k.RPM).Scan(&retry); err != nil {
		if ctx.Err() == nil {
			p.until.Store(time.Now().Add(10 * time.Second).UnixNano())
		}

		return 0, false
	}

	return retry, true
}
