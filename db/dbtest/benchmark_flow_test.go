package dbtest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/controllers"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/gateway"
	registrymocks "github.com/neutree-ai/neutree/internal/registry/mocks"
	"github.com/neutree-ai/neutree/internal/routes/benchmarks"
	"github.com/neutree-ai/neutree/internal/routes/jobs"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// These tests run the benchmark controller and the job routes against the real
// database. The test plays the job controller and the llm-bench tool. With
// TEST_KONG_ADMIN_URL and TEST_KONG_PROXY_URL (see make gateway-kong-test) the
// gateway is a real Kong; without them it is a map.

type fakeBenchmarkGateway struct {
	gateway.Gateway
	keys map[int]string
}

func (g *fakeBenchmarkGateway) SyncBenchmarkIdentity(identity *gateway.BenchmarkIdentity) error {
	g.keys[identity.BenchmarkID] = identity.Key
	return nil
}

func (g *fakeBenchmarkGateway) DeleteBenchmarkIdentity(id int) error {
	delete(g.keys, id)
	return nil
}

// crashingStorage loses the write of one phase, as a crash before it would.
type crashingStorage struct {
	storage.Storage
	phase v1.BenchmarkPhase
}

func (s *crashingStorage) UpdateBenchmark(id string, benchmark *v1.Benchmark) error {
	if benchmark.Status != nil && benchmark.Status.Phase == s.phase {
		return errors.New("crash")
	}

	return s.Storage.UpdateBenchmark(id, benchmark)
}

type benchmarkFlow struct {
	*benchmarkEnv
	store   *crashingStorage
	gw      gateway.Gateway
	fake    *fakeBenchmarkGateway // nil with a real Kong
	proxy   string
	api     string
	user    string
	content []byte

	id  int
	key string
}

func newBenchmarkFlow(t *testing.T) *benchmarkFlow {
	t.Helper()
	gin.SetMode(gin.TestMode)

	f := &benchmarkFlow{benchmarkEnv: newBenchmarkEnv(t), store: &crashingStorage{Storage: NewTestStorage(t)}, content: []byte("the dataset content")}
	f.user = f.token(benchmarkUserPermissions...)

	router := gin.New()
	benchmarks.RegisterBenchmarkJobRoutes(router.Group("/api/v1"), nil, &benchmarks.Dependencies{Storage: f.store, JwtSecret: TestJWTSecret})
	jobs.RegisterJobArtifactRoutes(router.Group("/api/v1"), nil, &jobs.Dependencies{Storage: f.store, JwtSecret: TestJWTSecret})

	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	f.api = server.URL

	sum := sha256.Sum256(f.content)
	mustExec(t, f.db, `INSERT INTO api.dataset_contents (dataset_id, size, sha256, data)
		SELECT id, $2, $3, $4 FROM api.datasets WHERE (metadata).name = $1`, f.dataset, len(f.content), hex.EncodeToString(sum[:]), f.content)
	require.NoError(t, f.exec(`UPDATE api.datasets SET status.content_sha256 = $2 WHERE (metadata).name = $1`, f.dataset, hex.EncodeToString(sum[:])))

	f.startGateway()
	f.insert("clusters", "Cluster", "served-model-cluster", `{"type":"kubernetes","image_registry":"bm-registry","config":{"kubernetes_config":{"kubeconfig":"x","router":{"replicas":1,"resources":{"cpu":"1","memory":"1Gi"},"access_mode":"LoadBalancer"}}}}`,
		fmt.Sprintf(`{"phase":"Running","dashboard_url":%q}`, f.upstream()))
	f.insert("image_registries", "ImageRegistry", "bm-registry", `{"url":"https://registry.example.com","repository":""}`, `{"phase":"Connected"}`)

	if f.fake == nil {
		f.exposeEndpoint()
	}

	require.NoError(t, f.exec(`UPDATE api.endpoints SET status.service_url = $2 WHERE (metadata).name = $1`, f.endpoint, f.serviceURL()))

	created := oneBenchmark(t)(f.create(f.user, newOrgName("bm-flow"), f.spec(), nil))
	f.id = created.ID

	return f
}

func (f *benchmarkFlow) insert(table, kind, name, spec, status string) {
	f.t.Helper()

	singular := strings.TrimSuffix(table, "s")
	if table == "image_registries" {
		singular = "image_registry"
	}

	mustExec(f.t, f.db, fmt.Sprintf(`INSERT INTO api.%s (api_version, kind, metadata, spec, status) VALUES ('v1', $1,
		jsonb_populate_record(NULL::api.metadata, jsonb_build_object('name', $2::text, 'workspace', $3::text)),
		jsonb_populate_record(NULL::api.%s_spec, $4::jsonb), jsonb_populate_record(NULL::api.%s_status, $5::jsonb))`,
		table, singular, singular), kind, name, f.workspace, spec, status)
	f.t.Cleanup(func() {
		_, _ = f.db.Exec(fmt.Sprintf(`DELETE FROM api.%s WHERE (metadata).workspace = $1`, table), f.workspace)
	})
}

func (f *benchmarkFlow) startGateway() {
	f.t.Helper()

	admin := os.Getenv("TEST_KONG_ADMIN_URL")
	f.proxy = os.Getenv("TEST_KONG_PROXY_URL")

	if admin == "" || f.proxy == "" {
		f.fake = &fakeBenchmarkGateway{keys: map[int]string{}}
		f.gw, f.proxy = f.fake, "http://gateway.example.com"

		return
	}

	gw, err := gateway.GetGateway("kong", gateway.GatewayOptions{
		AdminUrl: admin, ProxyUrl: f.proxy, LogRemoteWriteUrl: f.upstream(), Storage: f.store,
	})
	require.NoError(f.t, err)
	require.NoError(f.t, gw.Init())

	f.gw = gw
}

// upstream is the inference service, at the address Kong sees.
func (f *benchmarkFlow) upstream() string {
	f.t.Helper()

	listener, err := net.Listen("tcp", "0.0.0.0:0") //nolint:gosec // reached from the Kong container
	require.NoError(f.t, err)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"bm-model"}]}`))
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	f.t.Cleanup(server.Close)

	return fmt.Sprintf("http://host.docker.internal:%d", listener.Addr().(*net.TCPAddr).Port) //nolint:errcheck
}

func (f *benchmarkFlow) exposeEndpoint() {
	f.t.Helper()

	endpoints, err := f.store.ListEndpoint(storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->>name", Operator: "eq", Value: f.endpoint},
	}})
	require.NoError(f.t, err)
	require.Len(f.t, endpoints, 1)
	require.NoError(f.t, f.gw.SyncEndpoint(&endpoints[0]))
	f.t.Cleanup(func() { assert.NoError(f.t, f.gw.DeleteEndpoint(&endpoints[0])) })

	// A new route takes a while to reach every Kong worker. Wait for that, so
	// that later checks see the identity only.
	routed := 0

	require.Eventually(f.t, func() bool {
		if f.callEndpoint("") == http.StatusUnauthorized {
			routed++
		} else {
			routed = 0
		}

		return routed == 40
	}, 90*time.Second, 50*time.Millisecond)
}

// callEndpoint uses a new connection, so that calls spread over the workers.
func (f *benchmarkFlow) callEndpoint(key string) int {
	req, err := http.NewRequest(http.MethodGet, f.serviceURL()+"/v1/models", nil)
	if err != nil {
		return 0
	}

	req.Close = true
	req.Header.Set("Authorization", "Bearer "+key)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}

	resp.Body.Close()

	return resp.StatusCode
}

func (f *benchmarkFlow) serviceURL() string {
	return f.proxy + "/workspace/" + f.workspace + "/endpoint/" + f.endpoint
}

// sync is one reconcile by a control plane that has just started.
func (f *benchmarkFlow) sync() error {
	f.t.Helper()

	images := registrymocks.NewMockImageService(f.t)
	images.On("CheckImageExists", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(true, nil).Maybe()

	c, err := controllers.NewBenchmarkController(&controllers.BenchmarkControllerOption{
		Storage: f.store, ImageService: images, Gw: f.gw, JwtSecret: TestJWTSecret, APIExternalURL: f.api,
	})
	require.NoError(f.t, err)

	return c.Reconcile(f.get())
}

func (f *benchmarkFlow) get() *v1.Benchmark {
	f.t.Helper()

	benchmark, err := f.store.GetBenchmark(strconv.Itoa(f.id))
	require.NoError(f.t, err)

	return benchmark
}

func (f *benchmarkFlow) job() *v1.Job {
	f.t.Helper()

	found, err := f.store.ListJob(storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->>name", Operator: "eq", Value: "benchmark-" + strconv.Itoa(f.id)},
	}})
	require.NoError(f.t, err)
	require.Len(f.t, found, 1)

	return &found[0]
}

func (f *benchmarkFlow) jobStatus(status *v1.JobStatus) {
	f.t.Helper()
	require.NoError(f.t, f.store.UpdateJob(f.job().GetID(), &v1.Job{Status: status}))
}

func (f *benchmarkFlow) asJob(method, url, body string) (int, []byte) {
	f.t.Helper()

	token, err := auth.SignJobArtifactToken(TestJWTSecret, f.job().ID, f.workspace, time.Now().Add(time.Hour))
	require.NoError(f.t, err)

	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(f.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(f.t, err)

	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	require.NoError(f.t, err)

	return resp.StatusCode, data
}

// start runs the first sync and what the tool does with its URL.
func (f *benchmarkFlow) start() {
	f.t.Helper()
	require.NoError(f.t, f.sync())
	require.Equal(f.t, v1.BenchmarkPhaseRUNNING, f.get().Status.Phase, "%+v", f.get().Status)

	f.jobStatus(&v1.JobStatus{Phase: v1.JobPhaseRUNNING})

	url := f.job().Spec.Env["CONTROL_PLANE_BENCHMARK_URL"]

	code, body := f.asJob(http.MethodGet, url+"/run", "")
	require.Equal(f.t, http.StatusOK, code, string(body))

	var params benchmarks.RunParameters
	require.NoError(f.t, json.Unmarshal(body, &params))
	assert.Equal(f.t, "bm-model", params.Model)
	assert.Equal(f.t, f.serviceURL(), params.BaseURL)
	assert.Equal(f.t, 1800, params.LevelTimeoutSeconds)
	assert.Equal(f.t, f.get().Spec.Levels, params.Levels)

	f.key = params.APIKey

	code, body = f.asJob(http.MethodGet, url+"/content", "")
	require.Equal(f.t, http.StatusOK, code, string(body))
	assert.Equal(f.t, f.content, body)

	f.requireKey(true)
}

// requireKey checks whether the gateway accepts the key of the job.
func (f *benchmarkFlow) requireKey(works bool) {
	f.t.Helper()
	require.NotEmpty(f.t, f.key)

	if f.fake != nil {
		key, ok := f.fake.keys[f.id]
		require.Equal(f.t, works, ok)

		if works {
			require.Equal(f.t, f.key, key)
		}

		return
	}

	want := http.StatusUnauthorized
	if works {
		want = http.StatusOK
	}

	require.EventuallyWithT(f.t, func(c *assert.CollectT) {
		assert.Equal(c, want, f.callEndpoint(f.key))
	}, 20*time.Second, 100*time.Millisecond)
}

func (f *benchmarkFlow) upload(states ...string) {
	f.t.Helper()

	levels := []map[string]any{}
	for i, level := range f.get().Spec.Levels {
		entry := map[string]any{"concurrency": level.Concurrency, "requests": *level.Requests, "state": states[i], "succeeded": 0, "failed": 0, "skipped_too_long": 1}

		switch states[i] {
		case "completed":
			entry["succeeded"], entry["output_tokens_per_second"] = *level.Requests, 123.5
			entry["ttft_ms"] = map[string]any{"mean": 1.5, "p50": 1, "p90": 2, "p99": 3}
		case "timed_out", "running":
			entry["succeeded"] = 5
		case "failed":
			entry["failed"], entry["error"] = *level.Requests, map[string]any{"status": 500, "message": "boom", "count": *level.Requests}
		}

		levels = append(levels, entry)
	}

	code, body := f.asJob(http.MethodPut,
		fmt.Sprintf("%s/api/v1/jobs/%s/%s/artifacts/result.json", f.api, f.workspace, f.job().Metadata.Name), mustJSON(levels))
	require.Equal(f.t, http.StatusOK, code, string(body))
}

func (f *benchmarkFlow) requireEnd(phase v1.BenchmarkPhase, reason string, states ...v1.BenchmarkLevelState) *v1.BenchmarkStatus {
	f.t.Helper()

	status := f.get().Status
	require.Equal(f.t, phase, status.Phase, "%+v", status)
	require.Equal(f.t, reason, status.Reason)
	require.Len(f.t, status.Levels, len(states))

	for i := range states {
		assert.Equal(f.t, states[i], status.Levels[i].State)
	}

	assert.NotEmpty(f.t, status.CompletionTime)
	f.requireKey(false)
	f.requireKeyNotStored()

	code, _ := f.asJob(http.MethodGet, f.job().Spec.Env["CONTROL_PLANE_BENCHMARK_URL"]+"/run", "")
	assert.Equal(f.t, http.StatusForbidden, code)

	// The endpoint is free again.
	oneBenchmark(f.t)(f.create(f.user, newOrgName("bm-next"), f.spec(), nil))

	return status
}

// requireKeyNotStored looks in every table that a benchmark touches.
func (f *benchmarkFlow) requireKeyNotStored() {
	f.t.Helper()

	var dump bytes.Buffer

	for _, table := range []string{"benchmarks", "jobs", "job_artifacts", "endpoints", "datasets", "api_keys"} {
		var rows string
		require.NoError(f.t, f.db.QueryRow(fmt.Sprintf(`SELECT COALESCE(jsonb_agg(to_jsonb(t))::text, '') FROM api.%s t`, table)).Scan(&rows))
		dump.WriteString(rows)
	}

	require.Contains(f.t, dump.String(), "CONTROL_PLANE_BENCHMARK_URL")
	require.NotContains(f.t, dump.String(), f.key)
	require.NotContains(f.t, dump.String(), hex.EncodeToString([]byte(f.key)), "in a bytea column")
}

func (f *benchmarkFlow) patch(change func(b *v1.Benchmark) any) {
	f.t.Helper()

	code, body := postgrestAs(f.t, f.user, http.MethodPatch, "/benchmarks?id=eq."+strconv.Itoa(f.id), mustJSON(change(f.get())))
	require.Equal(f.t, http.StatusOK, code, body)
}

func (f *benchmarkFlow) cancel() {
	f.patch(func(b *v1.Benchmark) any {
		b.Spec.Cancel = true
		return map[string]any{"spec": b.Spec}
	})
}

func (f *benchmarkFlow) remove() {
	f.patch(func(b *v1.Benchmark) any {
		b.Metadata.DeletionTimestamp = time.Now().UTC().Format(time.RFC3339)
		return map[string]any{"metadata": b.Metadata}
	})
}

func TestBenchmarkFlowSuccess(t *testing.T) {
	f := newBenchmarkFlow(t)
	f.start()

	f.upload("running", "waiting")
	require.NoError(t, f.sync())

	status := f.get().Status
	assert.Equal(t, v1.BenchmarkLevelRUNNING, status.Levels[0].State)
	assert.Equal(t, 5, status.Levels[0].Succeeded)
	assert.NotEmpty(t, status.StartTime)

	f.upload("completed", "completed")
	f.jobStatus(&v1.JobStatus{Phase: v1.JobPhaseSUCCEEDED})
	require.NoError(t, f.sync())

	status = f.requireEnd(v1.BenchmarkPhaseSUCCEEDED, "", v1.BenchmarkLevelCOMPLETED, v1.BenchmarkLevelCOMPLETED)
	assert.InDelta(t, 123.5, *status.Levels[1].OutputTokensPerSecond, 0.01)
	assert.Equal(t, 1, status.Levels[1].SkippedTooLong)
	assert.Nil(t, status.Levels[1].TPOTMs)

	require.NoError(t, f.sync())
	assert.NotEmpty(t, f.job().GetDeletionTimestamp())
	assert.Zero(t, f.get().Status.JobID)
}

func TestBenchmarkFlowPartialTimeout(t *testing.T) {
	f := newBenchmarkFlow(t)
	f.start()
	f.upload("completed", "timed_out")
	f.jobStatus(&v1.JobStatus{Phase: v1.JobPhaseSUCCEEDED})
	require.NoError(t, f.sync())
	f.requireEnd(v1.BenchmarkPhaseSUCCEEDED, "", v1.BenchmarkLevelCOMPLETED, v1.BenchmarkLevelTIMEDOUT)
}

func TestBenchmarkFlowAllFailed(t *testing.T) {
	f := newBenchmarkFlow(t)
	f.start()
	f.upload("failed", "waiting")

	exitCode := 12
	f.jobStatus(&v1.JobStatus{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode, ExitCode: &exitCode, ErrorMessage: "no request succeeded: boom"})
	require.NoError(t, f.sync())

	status := f.requireEnd(v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonNoSuccessfulRequests, v1.BenchmarkLevelFAILED, v1.BenchmarkLevelINCOMPLETE)
	assert.Equal(t, "no request succeeded: boom", status.ErrorMessage)
	assert.Equal(t, 500, *status.Levels[0].Error.Status)
	assert.Empty(t, f.job().GetDeletionTimestamp(), "the job stays for its logs")
}

func TestBenchmarkFlowCancel(t *testing.T) {
	f := newBenchmarkFlow(t)
	f.start()
	f.upload("completed", "running")
	f.cancel()

	// The key is refused from here on, before the controller acts.
	code, _ := f.asJob(http.MethodGet, f.job().Spec.Env["CONTROL_PLANE_BENCHMARK_URL"]+"/run", "")
	assert.Equal(t, http.StatusForbidden, code)

	// The identity stays until the job has stopped.
	require.NoError(t, f.sync())
	assert.Equal(t, v1.BenchmarkPhaseRUNNING, f.get().Status.Phase)
	assert.True(t, f.job().Spec.Cancel)
	assert.Empty(t, f.job().GetDeletionTimestamp())
	f.requireKey(true)

	f.jobStatus(&v1.JobStatus{Phase: v1.JobPhaseCANCELLED})
	require.NoError(t, f.sync())
	status := f.requireEnd(v1.BenchmarkPhaseCANCELLED, v1.BenchmarkReasonCancelled, v1.BenchmarkLevelCOMPLETED, v1.BenchmarkLevelINCOMPLETE)
	assert.Equal(t, 20, status.Levels[0].Succeeded)
	assert.NotEmpty(t, f.job().GetDeletionTimestamp())
}

func TestBenchmarkFlowCrash(t *testing.T) {
	f := newBenchmarkFlow(t)

	// Between the creation of the job and the write of its ID.
	f.store.phase = v1.BenchmarkPhaseRUNNING
	require.Error(t, f.sync())
	job := f.job().ID

	code, _ := f.asJob(http.MethodGet, f.job().Spec.Env["CONTROL_PLANE_BENCHMARK_URL"]+"/run", "")
	assert.Equal(t, http.StatusConflict, code, "the tool retries")

	f.store.phase = ""
	f.start()
	assert.Equal(t, job, f.get().Status.JobID)

	// Between the deletion of the identity and the final write.
	f.upload("completed", "completed")
	f.jobStatus(&v1.JobStatus{Phase: v1.JobPhaseSUCCEEDED})

	f.store.phase = v1.BenchmarkPhaseSUCCEEDED
	require.Error(t, f.sync())
	assert.Equal(t, v1.BenchmarkPhaseRUNNING, f.get().Status.Phase)
	f.requireKey(false)

	f.store.phase = ""
	require.NoError(t, f.sync())
	f.requireEnd(v1.BenchmarkPhaseSUCCEEDED, "", v1.BenchmarkLevelCOMPLETED, v1.BenchmarkLevelCOMPLETED)
}

func TestBenchmarkFlowRestoresTheIdentity(t *testing.T) {
	f := newBenchmarkFlow(t)
	f.start()
	require.NoError(t, f.gw.DeleteBenchmarkIdentity(f.id))
	f.requireKey(false)
	require.NoError(t, f.sync())
	f.requireKey(true)
}

func TestBenchmarkFlowDelete(t *testing.T) {
	f := newBenchmarkFlow(t)
	f.start()
	f.remove()

	// The identity stays until the job has stopped.
	require.NoError(t, f.sync())
	assert.Equal(t, v1.BenchmarkPhaseRUNNING, f.get().Status.Phase)
	assert.True(t, f.job().Spec.Cancel)
	assert.Empty(t, f.job().GetDeletionTimestamp())
	f.requireKey(true)

	f.jobStatus(&v1.JobStatus{Phase: v1.JobPhaseCANCELLED})
	require.NoError(t, f.sync())
	assert.Equal(t, v1.BenchmarkPhaseDELETED, f.get().Status.Phase)
	f.requireKey(false)
	assert.NotEmpty(t, f.job().GetDeletionTimestamp())

	require.NoError(t, f.sync())
	_, err := f.store.GetBenchmark(strconv.Itoa(f.id))
	assert.ErrorIs(t, err, storage.ErrResourceNotFound)
}

func TestBenchmarkFlowEndpointDeleted(t *testing.T) {
	f := newBenchmarkFlow(t)
	f.start()
	f.upload("completed", "running")
	require.NoError(t, f.exec(`UPDATE api.endpoints SET metadata.deletion_timestamp = now() WHERE (metadata).name = $1`, f.endpoint))
	require.NoError(t, f.sync())

	status := f.get().Status
	assert.Equal(t, v1.BenchmarkPhaseFAILED, status.Phase)
	assert.Equal(t, v1.BenchmarkReasonInvalidTarget, status.Reason)
	assert.Equal(t, v1.BenchmarkLevelCOMPLETED, status.Levels[0].State)
	f.requireKey(false)
	assert.True(t, f.job().Spec.Cancel)
}

func TestBenchmarkFlowDatasetRecreated(t *testing.T) {
	f := newBenchmarkFlow(t)
	f.start()
	mustExec(t, f.db, `DELETE FROM api.datasets WHERE (metadata).name = $1 AND (metadata).workspace = $2`, f.dataset, f.workspace)
	createDataset(t, f.db, f.dataset, f.workspace, validAccessLogSpec, `ROW('Ready',NULL,NULL,NULL,NULL,NULL,NULL,NULL)::api.dataset_status`)

	code, body := f.asJob(http.MethodGet, f.job().Spec.Env["CONTROL_PLANE_BENCHMARK_URL"]+"/content", "")
	assert.Equal(t, http.StatusGone, code, string(body))
}
