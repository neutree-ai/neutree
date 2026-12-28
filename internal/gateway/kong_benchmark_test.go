package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.openly.dev/pointy"

	v1 "github.com/neutree-ai/neutree/api/v1"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestBenchmarkIdentityNeedsKeyAndTTL(t *testing.T) {
	k := &Kong{}
	assert.Error(t, k.SyncBenchmarkIdentity(&BenchmarkIdentity{BenchmarkID: 1, TTL: time.Hour}))
	// Kong keeps a key without a TTL forever.
	assert.Error(t, k.SyncBenchmarkIdentity(&BenchmarkIdentity{BenchmarkID: 1, Key: "bench_x"}))
}

// realKong is a running Kong with the neutree plugins; see make gateway-kong-test.
type realKong struct {
	*Kong
	t         *testing.T
	proxy     string
	workspace string

	mu   sync.Mutex
	logs []map[string]any
	raw  bytes.Buffer
}

func newRealKong(t *testing.T) *realKong {
	t.Helper()

	admin, proxy := os.Getenv("TEST_KONG_ADMIN_URL"), os.Getenv("TEST_KONG_PROXY_URL")
	if admin == "" || proxy == "" {
		t.Skip("needs TEST_KONG_ADMIN_URL and TEST_KONG_PROXY_URL; run make gateway-kong-test")
	}

	r := &realKong{t: t, proxy: proxy}

	upstream := r.listen(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/v1/models") {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m"}]}`))
			return
		}

		const usage = `"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`

		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"id\":\"1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
			fmt.Fprintf(w, "data: {\"id\":\"1\",\"model\":\"m\",\"choices\":[],%s}\n\ndata: [DONE]\n\n", usage)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],%s}`, usage)
	})
	logs := r.listen(func(_ http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)

		r.mu.Lock()
		defer r.mu.Unlock()

		r.raw.Write(body)

		var entry map[string]any
		if json.Unmarshal(body, &entry) == nil {
			r.logs = append(r.logs, entry)
		}
	})

	store := storagemocks.NewMockStorage(t)
	store.On("ListCluster", mock.Anything).Return([]v1.Cluster{{
		Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType}, Status: &v1.ClusterStatus{DashboardURL: upstream},
	}}, nil)

	gw, err := newKong(GatewayOptions{AdminUrl: admin, ProxyUrl: proxy, LogRemoteWriteUrl: logs, Storage: store})
	require.NoError(t, err)

	r.Kong = gw.(*Kong) //nolint:errcheck
	require.NoError(t, r.Init())
	// The log receiver has a new port in every run.
	require.NoError(t, r.syncPlugin(r.generateHttpLogPlugin()))
	// Kong would keep retrying to reach the receiver after this run.
	t.Cleanup(func() {
		assert.NoError(t, r.kongClient.Plugins.Delete(context.Background(), pointy.String("neutree-http-log")))
	})

	r.workspace = fmt.Sprintf("ws-%d", time.Now().UnixNano())

	for i, name := range []string{"target", "other"} {
		endpoint := &v1.Endpoint{ID: i + 1, Metadata: &v1.Metadata{Name: name, Workspace: r.workspace}, Spec: &v1.EndpointSpec{
			Cluster: "c", Model: &v1.ModelSpec{Task: v1.TextGenerationModelTask},
		}}
		require.NoError(t, r.SyncEndpoint(endpoint))
		t.Cleanup(func() { assert.NoError(t, r.DeleteEndpoint(endpoint)) })
	}

	r.settle()

	return r
}

// settle waits until every Kong worker has the routes and the log receiver of
// this run, which can take a minute. Later checks then see the identity only.
func (r *realKong) settle() {
	r.t.Helper()

	round := 0

	require.Eventually(r.t, func() bool {
		round++

		markers := []string{}

		for i := range 30 {
			for _, endpoint := range []string{"target", "other"} {
				marker := fmt.Sprintf("settle-%d-%d-%s", round, i, endpoint)
				if r.chat("bench_none", endpoint, marker, false) != http.StatusUnauthorized {
					return false
				}

				markers = append(markers, marker)
			}
		}

		time.Sleep(2 * time.Second)

		for _, marker := range markers {
			if r.findLog(marker) == nil {
				return false
			}
		}

		return true
	}, 3*time.Minute, time.Second)
}

// listen serves on all interfaces and returns the URL as Kong sees it.
func (r *realKong) listen(handler http.HandlerFunc) string {
	r.t.Helper()

	listener, err := net.Listen("tcp", "0.0.0.0:0") //nolint:gosec // reached from the Kong container
	require.NoError(r.t, err)

	server := httptest.NewUnstartedServer(handler)
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	r.t.Cleanup(server.Close)

	return fmt.Sprintf("http://host.docker.internal:%d", listener.Addr().(*net.TCPAddr).Port) //nolint:errcheck
}

func (r *realKong) chat(key, endpoint, marker string, stream bool) int {
	r.t.Helper()

	body := fmt.Sprintf(`{"model":"m","stream":%v,"messages":[{"role":"user","content":"hi"}]}`, stream)
	req, err := http.NewRequest(http.MethodPost, r.proxy+"/workspace/"+r.workspace+"/endpoint/"+endpoint+"/v1/chat/completions", strings.NewReader(body))
	require.NoError(r.t, err)
	// A new connection, so that calls spread over the workers.
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", marker)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(r.t, err)

	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, resp.Body)

	return resp.StatusCode
}

func (r *realKong) eventually(want int, call func() int) {
	r.t.Helper()

	require.EventuallyWithT(r.t, func(c *assert.CollectT) { assert.Equal(c, want, call()) }, 20*time.Second, 100*time.Millisecond)
}

// findLog returns the log entry of the request with this User-Agent, or nil.
func (r *realKong) findLog(marker string) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, entry := range r.logs {
		request, _ := entry["request"].(map[string]any)   //nolint:errcheck
		headers, _ := request["headers"].(map[string]any) //nolint:errcheck

		if headers["user-agent"] == marker {
			return entry
		}
	}

	return nil
}

func (r *realKong) log(marker string) map[string]any {
	r.t.Helper()
	require.Eventually(r.t, func() bool { return r.findLog(marker) != nil }, 15*time.Second, 100*time.Millisecond, "no log entry for %s", marker)

	return r.findLog(marker)
}

func testIdentity(t *testing.T, r *realKong, id int, ttl time.Duration) *BenchmarkIdentity {
	t.Helper()

	identity := &BenchmarkIdentity{
		BenchmarkID: id, Workspace: r.workspace, Endpoint: "target", TTL: ttl,
		Key: fmt.Sprintf("bench_%d_%d", id, time.Now().UnixNano()),
	}

	require.NoError(t, r.DeleteBenchmarkIdentity(id))
	t.Cleanup(func() { assert.NoError(t, r.DeleteBenchmarkIdentity(id)) })
	require.NoError(t, r.SyncBenchmarkIdentity(identity))

	return identity
}

func TestBenchmarkIdentityOnKong(t *testing.T) {
	r := newRealKong(t)
	ctx := context.Background()

	t.Run("reaches its endpoint only", func(t *testing.T) {
		key := testIdentity(t, r, 9001, time.Hour).Key

		r.eventually(http.StatusOK, func() int { return r.chat(key, "target", "warmup", false) })
		assert.Equal(t, http.StatusForbidden, r.chat(key, "other", "warmup", false))
		assert.Equal(t, http.StatusUnauthorized, r.chat("bench_wrong", "target", "warmup", false))
	})

	t.Run("is not metered", func(t *testing.T) {
		key := testIdentity(t, r, 9002, time.Hour).Key

		// The positive control: the consumer of a normal key on the same route.
		normal := fmt.Sprintf("sk_normal_%d", time.Now().UnixNano())
		consumer, err := r.kongClient.Consumers.Create(ctx, &kong.Consumer{CustomID: &normal})
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.kongClient.Consumers.Delete(ctx, consumer.ID) })

		_, err = r.kongClient.ACLs.Create(ctx, consumer.ID, &kong.ACLGroup{
			Group: pointy.String(BuildNeutreeACLGroup(r.workspace, ACLResourceEndpoint, "target")),
		})
		require.NoError(t, err)
		_, err = r.kongClient.KeyAuths.Create(ctx, consumer.ID, &kong.KeyAuth{Key: &normal})
		require.NoError(t, err)

		for _, credential := range []string{key, normal} {
			r.eventually(http.StatusOK, func() int { return r.chat(credential, "target", "warmup", false) })
		}

		for _, stream := range []bool{false, true} {
			require.Equal(t, http.StatusOK, r.chat(key, "target", fmt.Sprintf("benchmark-%v", stream), stream))
			require.Equal(t, http.StatusOK, r.chat(normal, "target", fmt.Sprintf("normal-%v", stream), stream))

			assert.NotContains(t, r.log(fmt.Sprintf("benchmark-%v", stream)), "ai")

			ai, _ := r.log(fmt.Sprintf("normal-%v", stream))["ai"].(map[string]any) //nolint:errcheck
			assert.Contains(t, ai, "trace")

			statistics, _ := ai["statistics"].(map[string]any) //nolint:errcheck
			usage, _ := statistics["usage"].(map[string]any)   //nolint:errcheck
			assert.EqualValues(t, 5, usage["total_tokens"])
		}

		require.Equal(t, http.StatusForbidden, r.chat(key, "other", "benchmark-refused", false))
		assert.NotContains(t, r.log("benchmark-refused"), "ai")

		r.mu.Lock()
		defer r.mu.Unlock()
		assert.NotContains(t, r.raw.String(), key)
	})

	t.Run("expires", func(t *testing.T) {
		key := testIdentity(t, r, 9003, 6*time.Second).Key

		r.eventually(http.StatusOK, func() int { return r.chat(key, "target", "warmup", false) })
		// Kong has the credential in its cache now.
		r.eventually(http.StatusUnauthorized, func() int { return r.chat(key, "target", "warmup", false) })
	})

	t.Run("stops working when deleted, and can be restored", func(t *testing.T) {
		identity := testIdentity(t, r, 9004, time.Hour)
		call := func() int { return r.chat(identity.Key, "target", "warmup", false) }

		r.eventually(http.StatusOK, call)
		require.NoError(t, r.DeleteBenchmarkIdentity(9004))
		r.eventually(http.StatusUnauthorized, call)
		require.NoError(t, r.DeleteBenchmarkIdentity(9004), "deleting twice succeeds")

		require.NoError(t, r.SyncBenchmarkIdentity(identity))
		r.eventually(http.StatusOK, call)
	})

	t.Run("repairs what is missing and changes nothing else", func(t *testing.T) {
		identity := testIdentity(t, r, 9005, time.Hour)

		consumer, err := r.kongClient.Consumers.Get(ctx, pointy.String("neutree-benchmark-9005"))
		require.NoError(t, err)

		check := func() *kong.KeyAuth {
			t.Helper()

			current, err := r.kongClient.Consumers.Get(ctx, consumer.ID)
			require.NoError(t, err)
			assert.Contains(t, current.Tags, pointy.String(UnmeteredConsumerTag))
			assert.Nil(t, current.CustomID)

			groups, _, err := r.kongClient.ACLs.ListForConsumer(ctx, consumer.ID, nil)
			require.NoError(t, err)
			require.Len(t, groups, 1)

			keys, _, err := r.kongClient.KeyAuths.ListForConsumer(ctx, consumer.ID, nil)
			require.NoError(t, err)
			require.Len(t, keys, 1)
			assert.Equal(t, identity.Key, *keys[0].Key)
			assert.Positive(t, *keys[0].TTL)

			return keys[0]
		}

		first := check()
		require.NoError(t, r.SyncBenchmarkIdentity(identity))
		assert.Equal(t, *first.ID, *check().ID)

		consumer.Tags = kong.StringSlice("other")
		_, err = r.kongClient.Consumers.Update(ctx, consumer)
		require.NoError(t, err)
		require.NoError(t, r.kongClient.KeyAuths.Delete(ctx, consumer.ID, first.ID))
		require.NoError(t, r.kongClient.ACLs.Delete(ctx, consumer.ID,
			pointy.String(BuildNeutreeACLGroup(r.workspace, ACLResourceEndpoint, "target"))))
		require.NoError(t, r.SyncBenchmarkIdentity(identity))
		assert.NotEqual(t, *first.ID, *check().ID)
	})

	t.Run("keeps the key out of errors", func(t *testing.T) {
		identity := *testIdentity(t, r, 9006, time.Hour)
		identity.BenchmarkID = 9007
		t.Cleanup(func() { assert.NoError(t, r.DeleteBenchmarkIdentity(9007)) })

		err := r.SyncBenchmarkIdentity(&identity)
		require.ErrorContains(t, err, "[redacted]")
		assert.NotContains(t, err.Error(), identity.Key)
	})
}

// fakeKongForBenchmark answers the admin calls of one identity and records the
// writes. existing is the consumer Kong has; empty means none.
func fakeKongForBenchmark(t *testing.T, existing, acls, keys string, keyStatus int) (*Kong, *[]string) {
	t.Helper()

	var writes []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		path := strings.TrimSuffix(r.URL.Path, "/")

		if r.Method != http.MethodGet {
			writes = append(writes, r.Method+" "+path)
		}

		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/acls"):
			_, _ = w.Write([]byte(`{"data":[` + acls + `]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/key-auth"):
			_, _ = w.Write([]byte(`{"data":[` + keys + `]}`))
		case r.Method == http.MethodGet && existing != "":
			_, _ = w.Write([]byte(existing))
		case r.Method == http.MethodGet || r.Method == http.MethodDelete && existing == "":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not found"}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(path, "/key-auth") && keyStatus != http.StatusCreated:
			w.WriteHeader(keyStatus)
			fmt.Fprintf(w, `{"message":"UNIQUE violation: %s"}`, strings.ReplaceAll(string(body), `"`, `'`))
		case path == "/consumers":
			assert.Contains(t, string(body), UnmeteredConsumerTag)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"c1"}`))
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"c1"}`))
		}
	}))
	t.Cleanup(server.Close)

	client, err := kong.NewClient(&server.URL, nil)
	require.NoError(t, err)

	return &Kong{kongClient: client}, &writes
}

func TestSyncBenchmarkIdentityCreatesWhatIsMissing(t *testing.T) {
	const (
		tagged   = `{"id":"c1","tags":["` + UnmeteredConsumerTag + `"]}`
		untagged = `{"id":"c1"}`
	)

	identity := &BenchmarkIdentity{BenchmarkID: 7, Workspace: "ws", Endpoint: "qwen", Key: "bench_secret", TTL: time.Hour}
	group := fmt.Sprintf(`{"id":"g","group":%q}`, BuildNeutreeACLGroup("ws", ACLResourceEndpoint, "qwen"))
	key := `{"id":"k","key":"bench_secret"}`

	tests := []struct {
		name, consumer, acls, keys string
		want                       []string
	}{
		// The key comes last: it must not work before the consumer is limited.
		{"nothing exists", "", "", "", []string{"POST /consumers", "POST /consumers/c1/acls", "POST /consumers/c1/key-auth"}},
		{"the tag is missing", untagged, group, key, []string{"PATCH /consumers/c1"}},
		{"stopped before the key", tagged, group, "", []string{"POST /consumers/c1/key-auth"}},
		{"complete", tagged, group, key, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, writes := fakeKongForBenchmark(t, tt.consumer, tt.acls, tt.keys, http.StatusCreated)
			require.NoError(t, k.SyncBenchmarkIdentity(identity))
			assert.Equal(t, tt.want, *writes)
		})
	}

	t.Run("an error does not show the key", func(t *testing.T) {
		k, _ := fakeKongForBenchmark(t, tagged, group, "", http.StatusConflict)
		err := k.SyncBenchmarkIdentity(identity)
		require.ErrorContains(t, err, "[redacted]")
		assert.NotContains(t, err.Error(), "bench_secret")
	})
}

func TestDeleteBenchmarkIdentity(t *testing.T) {
	for name, consumer := range map[string]string{"exists": `{"id":"c1"}`, "is already gone": ""} {
		t.Run(name, func(t *testing.T) {
			k, writes := fakeKongForBenchmark(t, consumer, "", "", http.StatusCreated)
			require.NoError(t, k.DeleteBenchmarkIdentity(7))
			assert.Equal(t, []string{"DELETE /consumers/neutree-benchmark-7"}, *writes)
		})
	}
}
