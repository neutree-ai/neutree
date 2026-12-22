package alert

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// referenceFingerprint is Prometheus' label set fingerprint written out:
// FNV-1a 64 over the sorted names, each name and value followed by 0xff.
func referenceFingerprint(labels map[string]string) string {
	names := make([]string, 0, len(labels))
	for name := range labels {
		names = append(names, name)
	}

	sort.Strings(names)

	h := fnv.New64a()
	for _, name := range names {
		h.Write([]byte(name))
		h.Write([]byte{0xff})
		h.Write([]byte(labels[name]))
		h.Write([]byte{0xff})
	}

	return fmt.Sprintf("%016x", h.Sum64())
}

func TestFingerprint(t *testing.T) {
	cases := []map[string]string{
		{},
		{"alertname": "EndpointUnavailable"},
		{"alertname": "EndpointUnavailable", "workspace": "default", "endpoint": "qwen", "severity": "critical"},
		{"alertname": "中文", "b": "", "a": "x"},
	}

	for _, labels := range cases {
		got := Fingerprint(labels)
		assert.Equal(t, referenceFingerprint(labels), got, "labels %v", labels)
		assert.Regexp(t, `^[0-9a-f]{16}$`, got)
	}

	// FNV-1a offset basis: the fingerprint of the empty label set.
	assert.Equal(t, "cbf29ce484222325", Fingerprint(map[string]string{}))
	assert.NotEqual(t, Fingerprint(map[string]string{"a": "b"}), Fingerprint(map[string]string{"a": "c"}))
}

type fakeRPC struct {
	calls  []fakeCall
	result func(name string, params map[string]interface{}) (string, error)
}

type fakeCall struct {
	name   string
	params map[string]interface{}
}

func (f *fakeRPC) CallDatabaseFunction(name string, params map[string]interface{}, result interface{}) error {
	f.calls = append(f.calls, fakeCall{name: name, params: params})

	raw, err := f.result(name, params)
	if err != nil {
		return err
	}

	if result == nil {
		return nil
	}

	return json.Unmarshal([]byte(raw), result)
}

func TestIngest(t *testing.T) {
	rpc := &fakeRPC{result: func(string, map[string]interface{}) (string, error) {
		return `{"created":1,"refreshed":0,"resolved":1,"ignored":0}`, nil
	}}

	firing := map[string]string{"alertname": "A", "workspace": "default"}
	resolved := map[string]string{"alertname": "B"}

	require.NoError(t, Ingest(rpc, []Alert{
		{Labels: firing, Annotations: map[string]string{"reason": "r"}},
		{Labels: resolved, EndsAt: time.Date(2026, 12, 1, 8, 0, 0, 0, time.FixedZone("CST", 8*3600))},
	}, "core:r"))
	require.Len(t, rpc.calls, 1)
	assert.Equal(t, "ingest_alerts", rpc.calls[0].name)
	assert.Equal(t, "core:r", rpc.calls[0].params["p_source"])

	body, err := json.Marshal(rpc.calls[0].params["p_alerts"])
	require.NoError(t, err)
	assert.JSONEq(t, fmt.Sprintf(`[
		{"fingerprint":%q,"labels":{"alertname":"A","workspace":"default"},"annotations":{"reason":"r"}},
		{"fingerprint":%q,"labels":{"alertname":"B"},"ends_at":"2026-12-01T00:00:00Z"}
	]`, Fingerprint(firing), Fingerprint(resolved)), string(body))

	// The RPC client hands back PostgREST's error body as the result.
	rpc.result = func(string, map[string]interface{}) (string, error) {
		return `{"code":"10347","message":"labels.alertname is required"}`, nil
	}
	assert.ErrorContains(t, Ingest(rpc, []Alert{{Labels: resolved}}, "core:r"), "labels.alertname is required")

	rpc.calls = nil
	require.NoError(t, Ingest(rpc, nil, "core:r"))
	assert.Empty(t, rpc.calls)
}

func TestIngestRejects(t *testing.T) {
	rpc := &fakeRPC{}

	for name, a := range map[string]Alert{
		"no alertname":     {Labels: map[string]string{"workspace": "default"}},
		"empty alertname":  {Labels: map[string]string{"alertname": ""}},
		"no labels":        {},
		"empty label name": {Labels: map[string]string{"alertname": "A", "": "x"}},
	} {
		assert.Error(t, Ingest(rpc, []Alert{{Labels: map[string]string{"alertname": "A"}}, a}, "core:r"), name)
	}

	assert.Empty(t, rpc.calls, "a rejected batch is not sent")
}
