package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.openly.dev/pointy"
)

// probeKongServer is a Kong stub for the probe consumer. consumer is the
// stored consumer JSON ("" when it does not exist); writes records every
// write as "<METHOD> <path> <body>".
func probeKongServer(t *testing.T, consumer, keyAuths, acls string) (*httptest.Server, *[]string) {
	var writes []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodGet {
			writes = append(writes, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/consumers/"+ProbeConsumerUsername:
			if consumer == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not found"}`))

				return
			}

			_, _ = w.Write([]byte(consumer))
		case r.Method == http.MethodPost && r.URL.Path == "/consumers":
			_, _ = w.Write([]byte(`{"id":"probe-1","username":"` + ProbeConsumerUsername + `"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/consumers/probe-1":
			_, _ = w.Write(body)
		case r.Method == http.MethodGet && r.URL.Path == "/consumers/probe-1/key-auth":
			_, _ = w.Write([]byte(`{"data":[` + keyAuths + `]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/consumers/probe-1/key-auth":
			_, _ = w.Write([]byte(`{"id":"ka-new"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/consumers/probe-1/key-auth/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/consumers/probe-1/acls":
			_, _ = w.Write([]byte(`{"data":[` + acls + `]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/consumers/probe-1/acls":
			_, _ = w.Write([]byte(`{"id":"acl-1"}`))
		default:
			t.Fatalf("unexpected Kong request: %s %s", r.Method, r.URL.String())
		}
	}))

	return server, &writes
}

func runSyncProbeConsumer(t *testing.T, server *httptest.Server) {
	t.Helper()

	client, err := kong.NewClient(pointy.String(server.URL), server.Client())
	require.NoError(t, err)

	require.NoError(t, (&Kong{kongClient: client, probeKey: "probe-key"}).syncProbeConsumer())
}

func decodeWrite(t *testing.T, write string) map[string]interface{} {
	t.Helper()

	_, body, _ := strings.Cut(strings.SplitN(write, " ", 2)[1], " ")

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(body), &out))

	return out
}

func TestSyncProbeConsumerCreates(t *testing.T) {
	server, writes := probeKongServer(t, "", "", "")
	defer server.Close()

	runSyncProbeConsumer(t, server)

	require.Len(t, *writes, 3)
	assert.True(t, strings.HasPrefix((*writes)[0], "POST /consumers "))
	created := decodeWrite(t, (*writes)[0])
	assert.Equal(t, ProbeConsumerUsername, created["username"])
	assert.Equal(t, []interface{}{UnmeteredConsumerTag}, created["tags"])
	assert.NotContains(t, created, "custom_id", "the probe is not an API key")

	assert.True(t, strings.HasPrefix((*writes)[1], "POST /consumers/probe-1/key-auth "))
	assert.Equal(t, "probe-key", decodeWrite(t, (*writes)[1])["key"])

	assert.True(t, strings.HasPrefix((*writes)[2], "POST /consumers/probe-1/acls "))
	assert.Equal(t, ProbeACLGroup, decodeWrite(t, (*writes)[2])["group"])
}

func TestSyncProbeConsumerReplacesStaleKeyAndTags(t *testing.T) {
	server, writes := probeKongServer(t,
		`{"id":"probe-1","username":"`+ProbeConsumerUsername+`"}`,
		`{"id":"ka-old","key":"old-leader-key"}`,
		`{"id":"acl-1","group":"`+ProbeACLGroup+`"}`)
	defer server.Close()

	runSyncProbeConsumer(t, server)

	require.Len(t, *writes, 3)
	assert.True(t, strings.HasPrefix((*writes)[0], "PATCH /consumers/probe-1 "))
	assert.Equal(t, []interface{}{UnmeteredConsumerTag}, decodeWrite(t, (*writes)[0])["tags"])
	assert.Equal(t, "DELETE /consumers/probe-1/key-auth/ka-old", (*writes)[1])
	assert.True(t, strings.HasPrefix((*writes)[2], "POST /consumers/probe-1/key-auth "))
}

func TestSyncProbeConsumerUpToDate(t *testing.T) {
	server, writes := probeKongServer(t,
		`{"id":"probe-1","username":"`+ProbeConsumerUsername+`","tags":["`+UnmeteredConsumerTag+`"]}`,
		`{"id":"ka-1","key":"probe-key"}`,
		`{"id":"acl-1","group":"`+ProbeACLGroup+`"}`)
	defer server.Close()

	runSyncProbeConsumer(t, server)

	assert.Empty(t, *writes)
}

// The probe rule calls this alone when the gateway forgets the probe
// credential; it must not redo the rest of Init, which the stub would refuse.
func TestKongSyncProbeConsumerIsOnlyTheProbePart(t *testing.T) {
	server, writes := probeKongServer(t, "", "", "")
	defer server.Close()

	client, err := kong.NewClient(pointy.String(server.URL), server.Client())
	require.NoError(t, err)

	var syncer ProbeConsumerSyncer = &Kong{kongClient: client, probeKey: "probe-key"}
	require.NoError(t, syncer.SyncProbeConsumer())
	assert.Len(t, *writes, 3)

	require.NoError(t, (&Kong{kongClient: client}).SyncProbeConsumer(), "no key, no probe consumer")
	assert.Len(t, *writes, 3)
}
