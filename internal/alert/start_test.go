package alert

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMarkStaleDrainsUntilShortBatch(t *testing.T) {
	results := []int{batchSize, 3}
	rpc := &fakeRPC{result: func(string, map[string]interface{}) (string, error) {
		n := results[0]
		results = results[1:]

		return strconv.Itoa(n), nil
	}}

	markStale(rpc)

	assert.Len(t, rpc.calls, 2)
	assert.Equal(t, "mark_stale_alerts", rpc.calls[0].name)
	assert.Equal(t, map[string]interface{}{"p_limit": batchSize}, rpc.calls[0].params)
}

func TestCleanupHistoryKeepsStaleAlerts(t *testing.T) {
	// Only resolved alerts and finished notifications expire.
	rpc := &fakeRPC{result: func(string, map[string]interface{}) (string, error) { return "0", nil }}

	cleanupHistory(rpc)

	got := map[string]interface{}{}
	for _, c := range rpc.calls {
		got[c.name] = c.params["p_older_than"]
	}

	assert.Equal(t, map[string]interface{}{
		"cleanup_resolved_alerts":     "365 days",
		"cleanup_alert_notifications": "7 days",
	}, got)
}
