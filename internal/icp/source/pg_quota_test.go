package source

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/stretchr/testify/require"
)

type bucketSet map[state.QuotaBucket]bool

func (want bucketSet) Match(value driver.Value) bool {
	var buckets []state.QuotaBucket
	s, ok := value.(string)
	if !ok || json.Unmarshal([]byte(s), &buckets) != nil || len(buckets) != len(want) {
		return false
	}
	seen := bucketSet{}
	for _, b := range buckets {
		if !want[b] || seen[b] {
			return false
		}
		seen[b] = true
	}
	return true
}

func TestQuotaLedgerRefresh(t *testing.T) {
	db, m := deltaDB(t)
	var store state.Store
	limit := int64(10)
	key := state.APIKey{ID: "k", SecretHash: state.HashSecret("one"), CanInvoke: true, OwnerID: "owner", GroupTokenPool: true,
		TokenQuota: &state.TokenQuota{Limit: 100}, AllowedModels: []state.AllowedModel{{Model: "m", TokenLimit: &limit}}}
	second := state.APIKey{ID: "k2", SecretHash: state.HashSecret("two"), CanInvoke: true, OwnerID: key.OwnerID, GroupTokenPool: true, TokenQuota: &state.TokenQuota{Limit: 100}}
	require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{APIKeys: map[string]state.APIKey{key.ID: key, second.ID: second}})))
	model := state.QuotaBucket{KeyID: key.ID, Model: "m"}
	pool := state.QuotaBucket{OwnerID: key.OwnerID}
	total := state.QuotaBucket{KeyID: second.ID}
	batch := bucketSet{model: true, pool: true, total: true}
	expect := func(level int64, fail bool) {
		m.ExpectBegin()
		m.ExpectExec("SET LOCAL request.jwt.claim.role = 'service_role'").WillReturnResult(sqlmock.NewResult(0, 0))
		q := m.ExpectQuery("api.api_key_own_remaining.*").WithArgs(batch)
		if fail {
			q.WillReturnError(errors.New("read failure"))
			m.ExpectRollback()
			return
		}
		q.WillReturnRows(sqlmock.NewRows([]string{"key", "owner", "model", "type", "endpoint", "balance"}).
			AddRow("k", nil, "m", nil, nil, level).AddRow(nil, "owner", nil, nil, nil, 20).AddRow("k2", nil, nil, nil, nil, nil))
		m.ExpectCommit()
	}
	changed := make(chan struct{}, 1)
	changed <- struct{}{}
	src := PGQuotaSource{DB: db, Store: &store, Changed: changed, Interval: 10 * time.Millisecond}
	expect(9, false)
	expect(0, true)
	expect(7, false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	first, err := src.Snapshot(ctx)
	require.NoError(t, err)
	require.NoError(t, store.ApplyQuota(first))
	b := store.Balances()
	require.EqualValues(t, 9, b[model].Load())
	b[model].Add(-5)
	require.Nil(t, b[total])

	err = src.Run(ctx, func(ctx context.Context, e event.Event) error {
		require.EqualValues(t, 4, store.Balances()[model].Load())
		require.NoError(t, store.ApplyQuota(e))
		b := store.Balances()
		require.EqualValues(t, 7, b[model].Load())
		require.EqualValues(t, 20, b[pool].Load())
		cancel()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
}
