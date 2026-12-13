package alert

import (
	"encoding/json"
	"errors"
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

func TestPrepare(t *testing.T) {
	starts := time.Date(2026, 12, 1, 8, 0, 0, 0, time.FixedZone("CST", 8*3600))

	records, err := Prepare([]PostableAlert{
		{Labels: map[string]string{"alertname": "A", "workspace": "default"}, StartsAt: starts, GeneratorURL: "http://vmalert"},
		{Labels: map[string]string{"alertname": "B"}, EndsAt: starts},
	})
	require.NoError(t, err)
	require.Len(t, records, 2)

	assert.Equal(t, Fingerprint(map[string]string{"alertname": "A", "workspace": "default"}), records[0].Fingerprint)
	require.NotNil(t, records[0].StartsAt)
	assert.Equal(t, time.UTC, records[0].StartsAt.Location())
	assert.True(t, records[0].StartsAt.Equal(starts))
	assert.Nil(t, records[0].EndsAt)
	assert.Equal(t, "http://vmalert", records[0].GeneratorURL)

	assert.Nil(t, records[1].StartsAt)
	require.NotNil(t, records[1].EndsAt)

	body, err := json.Marshal(IngestParams(records[1:], "core:x"))
	require.NoError(t, err)
	assert.JSONEq(t, fmt.Sprintf(`{"p_source":"core:x","p_alerts":[{"fingerprint":%q,"labels":{"alertname":"B"},"ends_at":"2026-12-01T00:00:00Z"}]}`,
		records[1].Fingerprint), string(body))
}

func TestPrepareRejects(t *testing.T) {
	tooMany := make([]PostableAlert, MaxAlertsPerRequest+1)
	for i := range tooMany {
		tooMany[i] = PostableAlert{Labels: map[string]string{"alertname": "A"}}
	}

	for name, alerts := range map[string][]PostableAlert{
		"no alertname":     {{Labels: map[string]string{"workspace": "default"}}},
		"empty alertname":  {{Labels: map[string]string{"alertname": ""}}},
		"no labels":        {{}},
		"empty label name": {{Labels: map[string]string{"alertname": "A", "": "x"}}},
		"too many":         tooMany,
	} {
		_, err := Prepare(alerts)

		var verr *ValidationError
		assert.True(t, errors.As(err, &verr), "%s: got %v", name, err)
	}

	records, err := Prepare(nil)
	require.NoError(t, err)
	assert.Empty(t, records)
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
		return `{"created":1,"refreshed":0,"resolved":0,"ignored":0}`, nil
	}}

	res, err := Ingest(rpc, []PostableAlert{{Labels: map[string]string{"alertname": "A"}}}, "core:r")
	require.NoError(t, err)
	assert.Equal(t, &IngestResult{Created: 1}, res)
	require.Len(t, rpc.calls, 1)
	assert.Equal(t, "ingest_alerts", rpc.calls[0].name)
	assert.Equal(t, "core:r", rpc.calls[0].params["p_source"])

	// The RPC client hands back PostgREST's error body as the result.
	rpc.result = func(string, map[string]interface{}) (string, error) {
		return `{"code":"10350","message":"permission denied"}`, nil
	}
	_, err = Ingest(rpc, []PostableAlert{{Labels: map[string]string{"alertname": "A"}}}, "core:r")
	assert.Error(t, err)

	rpc.calls = nil
	res, err = Ingest(rpc, nil, "core:r")
	require.NoError(t, err)
	assert.Equal(t, &IngestResult{}, res)
	assert.Empty(t, rpc.calls)
}
