package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/lease"
)

type leaseAcquireRow struct {
	acquired         bool
	holder           sql.NullString
	expiresAt        sql.NullTime
	releaseRequested bool
}

func leaseKey(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("test-%s-%d", t.Name(), time.Now().UnixNano())
}

func leaseAcquire(t *testing.T, db *sql.DB, key, owner string, ttlMs int64) leaseAcquireRow {
	t.Helper()

	var r leaseAcquireRow
	if err := db.QueryRow(`SELECT acquired, holder, expires_at, release_requested FROM api.lease_acquire($1, $2, $3)`,
		key, owner, ttlMs).Scan(&r.acquired, &r.holder, &r.expiresAt, &r.releaseRequested); err != nil {
		t.Fatalf("lease_acquire(%s, %s): %v", key, owner, err)
	}

	return r
}

func leaseRenew(t *testing.T, db *sql.DB, key, owner string, ttlMs int64) (bool, bool) {
	t.Helper()

	var renewed, requested bool
	if err := db.QueryRow(`SELECT renewed, release_requested FROM api.lease_renew($1, $2, $3)`,
		key, owner, ttlMs).Scan(&renewed, &requested); err != nil {
		t.Fatalf("lease_renew(%s, %s): %v", key, owner, err)
	}

	return renewed, requested
}

func leaseBool(t *testing.T, db *sql.DB, query string, args ...any) bool {
	t.Helper()

	var b bool
	if err := db.QueryRow(query, args...).Scan(&b); err != nil {
		t.Fatalf("%s: %v", query, err)
	}

	return b
}

// leaseExpire moves the lease into the past instead of sleeping through a TTL.
func leaseExpire(t *testing.T, db *sql.DB, key string) {
	t.Helper()

	if _, err := db.Exec(`UPDATE neutree_lease.leases SET expires_at = now() - interval '1 second' WHERE lease_key = $1`, key); err != nil {
		t.Fatalf("expire %s: %v", key, err)
	}
}

func TestLeaseRPCs(t *testing.T) {
	db := GetTestDB(t)

	t.Run("a held lease is exclusive", func(t *testing.T) {
		key := leaseKey(t)

		if r := leaseAcquire(t, db, key, "a", 30000); !r.acquired {
			t.Fatalf("first acquire should succeed: %+v", r)
		}

		r := leaseAcquire(t, db, key, "b", 30000)
		if r.acquired {
			t.Fatal("a second owner must not acquire a live lease")
		}

		if r.holder.String != "a" || !r.expiresAt.Valid {
			t.Errorf("a failed acquire should name the holder and expiry, got %+v", r)
		}
	})

	t.Run("an expired lease can be taken by another owner", func(t *testing.T) {
		key := leaseKey(t)
		leaseAcquire(t, db, key, "a", 30000)
		leaseBool(t, db, `SELECT api.lease_request_release($1)`, key)
		leaseExpire(t, db, key)

		r := leaseAcquire(t, db, key, "b", 30000)
		if !r.acquired || r.holder.String != "b" {
			t.Fatalf("b should take the expired lease, got %+v", r)
		}

		if r.releaseRequested {
			t.Error("a takeover must not inherit the previous holder's release request")
		}

		if renewed, _ := leaseRenew(t, db, key, "a", 30000); renewed {
			t.Error("the previous holder must not renew a lease taken over by b")
		}
	})

	t.Run("the holder can acquire again and extends the lease", func(t *testing.T) {
		key := leaseKey(t)
		first := leaseAcquire(t, db, key, "a", 1000)

		again := leaseAcquire(t, db, key, "a", 60000)
		if !again.acquired {
			t.Fatal("re-entry by the holder should succeed")
		}

		if !again.expiresAt.Time.After(first.expiresAt.Time) {
			t.Errorf("re-entry should extend the expiry: %s -> %s", first.expiresAt.Time, again.expiresAt.Time)
		}
	})

	t.Run("only the holder can renew, and not after expiry", func(t *testing.T) {
		key := leaseKey(t)
		leaseAcquire(t, db, key, "a", 30000)

		if renewed, _ := leaseRenew(t, db, key, "b", 30000); renewed {
			t.Error("a non-holder must not renew")
		}

		if renewed, _ := leaseRenew(t, db, key, "a", 30000); !renewed {
			t.Error("the holder should renew")
		}

		leaseExpire(t, db, key)

		if renewed, _ := leaseRenew(t, db, key, "a", 30000); renewed {
			t.Error("an expired lease must not be renewed; the holder has lost it")
		}

		if renewed, _ := leaseRenew(t, db, leaseKey(t), "a", 30000); renewed {
			t.Error("renewing a missing lease must fail")
		}
	})

	t.Run("a release request reaches the holder on renew", func(t *testing.T) {
		key := leaseKey(t)
		leaseAcquire(t, db, key, "a", 30000)

		if _, requested := leaseRenew(t, db, key, "a", 30000); requested {
			t.Fatal("no release was requested yet")
		}

		if !leaseBool(t, db, `SELECT api.lease_request_release($1)`, key) {
			t.Fatal("request_release on a live lease should report true")
		}

		if _, requested := leaseRenew(t, db, key, "a", 30000); !requested {
			t.Error("renew should report the release request")
		}

		if r := leaseAcquire(t, db, key, "a", 30000); !r.releaseRequested {
			t.Error("re-entry by the holder should keep the release request")
		}

		if leaseBool(t, db, `SELECT api.lease_request_release($1)`, leaseKey(t)) {
			t.Error("request_release without a live holder should report false")
		}
	})

	t.Run("release deletes only the caller's own lease", func(t *testing.T) {
		key := leaseKey(t)
		leaseAcquire(t, db, key, "a", 30000)

		if leaseBool(t, db, `SELECT api.lease_release($1, $2)`, key, "b") {
			t.Fatal("b must not release a's lease")
		}

		if r := leaseAcquire(t, db, key, "b", 30000); r.acquired {
			t.Fatal("a's lease should still stand")
		}

		if !leaseBool(t, db, `SELECT api.lease_release($1, $2)`, key, "a") {
			t.Fatal("a should release its own lease")
		}

		if r := leaseAcquire(t, db, key, "b", 30000); !r.acquired {
			t.Error("b should acquire after a released")
		}
	})

	t.Run("invalid arguments are rejected", func(t *testing.T) {
		for _, args := range [][]any{{"", "a", 1000}, {"k", "", 1000}, {"k", "a", 0}} {
			if _, err := db.Exec(`SELECT * FROM api.lease_acquire($1, $2, $3)`, args...); err == nil {
				t.Errorf("lease_acquire%v should fail", args)
			}
		}
	})

	t.Run("concurrent acquires: exactly one wins", func(t *testing.T) {
		key := leaseKey(t)

		const n = 16

		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			winners []string
			errs    []error
		)

		db.SetMaxOpenConns(n + 2)

		start := make(chan struct{})

		for i := range n {
			wg.Add(1)

			go func(owner string) {
				defer wg.Done()
				<-start

				var acquired bool

				err := db.QueryRow(`SELECT acquired FROM api.lease_acquire($1, $2, 30000)`, key, owner).Scan(&acquired)

				mu.Lock()
				defer mu.Unlock()

				if err != nil {
					errs = append(errs, err)
				} else if acquired {
					winners = append(winners, owner)
				}
			}(fmt.Sprintf("owner-%d", i))
		}

		close(start)
		wg.Wait()

		if len(errs) > 0 {
			t.Fatalf("concurrent acquire errors: %v", errs)
		}

		if len(winners) != 1 {
			t.Fatalf("want exactly one winner, got %v", winners)
		}

		var holder string
		if err := db.QueryRow(`SELECT holder FROM neutree_lease.leases WHERE lease_key = $1`, key).Scan(&holder); err != nil {
			t.Fatal(err)
		}

		if holder != winners[0] {
			t.Errorf("stored holder %s, winner %s", holder, winners[0])
		}
	})

	t.Run("the lease table is logged", func(t *testing.T) {
		var persistence string
		if err := db.QueryRow(`SELECT relpersistence FROM pg_class WHERE oid = 'neutree_lease.leases'::regclass`).Scan(&persistence); err != nil {
			t.Fatal(err)
		}

		if persistence != "p" {
			t.Errorf("relpersistence = %q, want p: an unlogged table is lost on failover", persistence)
		}
	})
}

// The same RPCs through PostgREST with the control plane's service token, as
// neutree-api calls them.
func TestLeaseThroughPostgREST(t *testing.T) {
	c := lease.NewClient(NewTestStorage(t))
	key := leaseKey(t)
	opts := lease.HoldOptions{TTL: 3 * time.Second}

	l, err := c.Hold(context.Background(), key, "a", opts)
	if err != nil {
		t.Fatalf("hold: %v", err)
	}

	if _, err := c.Hold(context.Background(), key, "b", opts); err == nil {
		t.Fatal("b must not hold a's lease")
	}

	if ok, err := c.RequestRelease(key); err != nil || !ok {
		t.Fatalf("request release = %v, %v", ok, err)
	}

	select {
	case <-l.ReleaseRequested():
	case <-time.After(opts.TTL):
		t.Fatal("the holder did not see the release request")
	}

	if err := l.Context().Err(); err != nil {
		t.Fatalf("the lease should still be held after renews: %v", context.Cause(l.Context()))
	}

	if err := l.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), opts.TTL)
	defer cancel()

	b, err := c.WaitHold(ctx, key, "b", opts)
	if err != nil {
		t.Fatalf("b should get the released lease: %v", err)
	}

	if err := b.Release(); err != nil {
		t.Fatalf("release b: %v", err)
	}
}

func TestLeaseRPCsAreServiceRoleOnly(t *testing.T) {
	calls := map[string]string{
		"/rpc/lease_acquire":         mustJSON(map[string]any{"p_key": "k", "p_owner": "x", "p_ttl_ms": 1000}),
		"/rpc/lease_renew":           mustJSON(map[string]any{"p_key": "k", "p_owner": "x", "p_ttl_ms": 1000}),
		"/rpc/lease_release":         mustJSON(map[string]any{"p_key": "k", "p_owner": "x"}),
		"/rpc/lease_request_release": mustJSON(map[string]any{"p_key": "k"}),
	}

	admin := adminToken(t)

	for path, body := range calls {
		for who, token := range map[string]string{"api_user": admin, "anonymous": ""} {
			code, raw := postgrestAs(t, token, http.MethodPost, path, body)
			if code != http.StatusForbidden && code != http.StatusUnauthorized {
				t.Errorf("%s %s = HTTP %d, want 401 or 403: %s", who, path, code, raw)
			}
		}
	}

	// The table has no REST surface at all.
	if code, raw := postgrestAs(t, admin, http.MethodGet, "/leases", ""); code < 400 {
		t.Errorf("GET /leases = HTTP %d, want an error: %s", code, raw)
	}
}
