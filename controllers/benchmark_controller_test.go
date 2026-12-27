package controllers

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/component"
	"github.com/neutree-ai/neutree/internal/gateway"
	"github.com/neutree-ai/neutree/internal/registry"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const benchmarkTestJobID = 42

// benchmarkWorld is the state around the controller. Methods it does not
// implement panic, which shows an unexpected call.
type benchmarkWorld struct {
	storage.Storage

	t          *testing.T
	benchmark  *v1.Benchmark
	endpoints  []v1.Endpoint
	clusters   []v1.Cluster
	registries []v1.ImageRegistry
	datasets   []v1.Dataset
	job        *v1.Job
	result     string
	images     registry.ImageService

	identity *gateway.BenchmarkIdentity
	events   []string
	// fail makes the named event fail.
	fail map[string]error
	// now is the clock of the controller, which survives between syncs.
	now        time.Time
	controller *BenchmarkController
	// written is every status and job the controller stored.
	written bytes.Buffer
}

func (w *benchmarkWorld) event(name string) error {
	w.events = append(w.events, name)
	return w.fail[name]
}

func (w *benchmarkWorld) ListEndpoint(storage.ListOption) ([]v1.Endpoint, error) {
	return w.endpoints, nil
}
func (w *benchmarkWorld) ListCluster(storage.ListOption) ([]v1.Cluster, error) {
	return w.clusters, nil
}
func (w *benchmarkWorld) ListImageRegistry(storage.ListOption) ([]v1.ImageRegistry, error) {
	return w.registries, nil
}
func (w *benchmarkWorld) ListDataset(storage.ListOption) ([]v1.Dataset, error) {
	return w.datasets, nil
}

func (w *benchmarkWorld) ListJob(option storage.ListOption) ([]v1.Job, error) {
	assert.Equal(w.t, byWorkspaceName("default", "benchmark-5"), option)

	if w.job == nil {
		return nil, nil
	}

	return []v1.Job{*w.job}, nil
}

func (w *benchmarkWorld) GetJob(id string) (*v1.Job, error) {
	if w.job == nil || w.job.GetID() != id {
		return nil, storage.ErrResourceNotFound
	}

	copied := *w.job

	return &copied, nil
}

func (w *benchmarkWorld) CreateJob(job *v1.Job) error {
	require.NoError(w.t, json.NewEncoder(&w.written).Encode(job))

	created := *job
	created.ID = benchmarkTestJobID
	w.job = &created

	return w.event("create job")
}

func (w *benchmarkWorld) UpdateJob(_ string, job *v1.Job) error {
	if job.Metadata != nil {
		w.job.Metadata = job.Metadata
		return w.event("delete job")
	}

	w.job.Spec = job.Spec

	return w.event("cancel job")
}

func (w *benchmarkWorld) GenericQuery(table, fields string, _ []storage.Filter, result interface{}) error {
	assert.Equal(w.t, storage.JOB_ARTIFACT_TABLE, table)
	assert.Equal(w.t, "data_json", fields)

	rows := "[]"
	if w.result != "" {
		rows = fmt.Sprintf(`[{"data_json":%s}]`, w.result)
	}

	return json.Unmarshal([]byte(rows), result)
}

func (w *benchmarkWorld) UpdateBenchmark(id string, benchmark *v1.Benchmark) error {
	assert.Equal(w.t, "5", id)
	assert.Nil(w.t, benchmark.Spec)
	assert.Nil(w.t, benchmark.Metadata)

	data, err := json.Marshal(benchmark.Status)
	require.NoError(w.t, err)
	w.written.Write(data)

	if err := w.event("write " + string(benchmark.Status.Phase)); err != nil {
		return err
	}

	w.benchmark.Status = &v1.BenchmarkStatus{}

	return json.Unmarshal(data, w.benchmark.Status)
}

func (w *benchmarkWorld) DeleteBenchmark(string) error {
	w.benchmark = nil
	return w.event("remove row")
}

type benchmarkGateway struct {
	gateway.Gateway
	*benchmarkWorld
}

func (w benchmarkGateway) SyncBenchmarkIdentity(identity *gateway.BenchmarkIdentity) error {
	if err := w.event("sync identity"); err != nil {
		return err
	}

	w.identity = identity

	return nil
}

func (w benchmarkGateway) DeleteBenchmarkIdentity(id int) error {
	assert.Equal(w.t, 5, id)

	if err := w.event("delete identity"); err != nil {
		return err
	}

	w.identity = nil

	return nil
}

func newBenchmarkWorld(t *testing.T) *benchmarkWorld {
	t.Helper()

	few, many, seconds, replicas := 20, 80, 1800, 2

	return &benchmarkWorld{
		t: t, fail: map[string]error{}, images: imageServiceAnswering(t, true, nil),
		benchmark: &v1.Benchmark{
			ID:       5,
			Metadata: &v1.Metadata{Name: "bm", Workspace: "default"},
			Spec: &v1.BenchmarkSpec{
				Endpoint: "qwen", Dataset: "peak", LevelTimeoutSeconds: &seconds,
				Levels: []v1.BenchmarkLevel{{Concurrency: 1, Requests: &few}, {Concurrency: 8, Requests: &many}},
			},
		},
		endpoints: []v1.Endpoint{{
			Metadata: &v1.Metadata{Name: "qwen", Workspace: "default"},
			Spec: &v1.EndpointSpec{
				Cluster: "c1", Model: &v1.ModelSpec{Name: "Qwen", Version: "v2"},
				Engine:    &v1.EndpointEngineSpec{Engine: "vllm", Version: "v0.32.0"},
				Replicas:  v1.ReplicaSpec{Num: &replicas},
				Variables: map[string]any{"engine_args": map[string]any{"max_model_len": 8192}},
				Env:       map[string]string{"HF_TOKEN": "ENV-SECRET"},
			},
			Status: &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING, ServedModels: []string{"qwen-served", "lora"}},
		}},
		clusters: []v1.Cluster{{Spec: &v1.ClusterSpec{ImageRegistry: "r1"}}},
		registries: []v1.ImageRegistry{{
			Spec:   &v1.ImageRegistrySpec{URL: "https://registry.example.com", Repository: "mirror"},
			Status: &v1.ImageRegistryStatus{Phase: v1.ImageRegistryPhaseCONNECTED},
		}},
		datasets: []v1.Dataset{{
			ID: 7, Metadata: &v1.Metadata{Name: "peak", Workspace: "default", DisplayName: "Peak"},
			Spec: &v1.DatasetSpec{SourceType: v1.DatasetSourceAccessLog},
			Status: &v1.DatasetStatus{Phase: v1.DatasetPhaseREADY, ContentSHA256: "abc", Summary: &v1.DatasetSummary{
				Requests: 100, InputHistogram: &v1.DatasetHistogram{}, OutputHistogram: &v1.DatasetHistogram{},
			}},
		}},
	}
}

func (w *benchmarkWorld) sync() error {
	w.t.Helper()

	if w.controller == nil {
		c, err := NewBenchmarkController(&BenchmarkControllerOption{
			Storage: w, ImageService: w.images, Gw: benchmarkGateway{benchmarkWorld: w}, JwtSecret: "secret", APIExternalURL: "http://api.example.com/",
		})
		require.NoError(w.t, err)

		c.now = func() time.Time { return w.now }
		w.controller = c
	}

	w.events = nil

	return w.controller.Reconcile(w.benchmark)
}

// running is a world whose benchmark has started.
func runningBenchmarkWorld(t *testing.T) *benchmarkWorld {
	t.Helper()

	w := newBenchmarkWorld(t)
	require.NoError(t, w.sync())
	require.Equal(t, v1.BenchmarkPhaseRUNNING, w.benchmark.Status.Phase)

	return w
}

func (w *benchmarkWorld) jobEnds(phase v1.JobPhase, exitCode int, message string) {
	w.job.Status = &v1.JobStatus{Phase: phase, ErrorMessage: message}
	if exitCode != 0 {
		w.job.Status.Reason, w.job.Status.ExitCode = v1.JobReasonExitCode, &exitCode
	}
}

func benchmarkResult(states ...string) string {
	levels := make([]string, 0, len(states))

	for i, state := range states {
		succeeded := map[string]int{"completed": 20, "running": 5, "timed_out": 7}[state]
		levels = append(levels, fmt.Sprintf(`{"concurrency":%d,"requests":%d,"state":%q,"succeeded":%d,"failed":0,"ttft_ms":null}`,
			[]int{1, 8}[i], []int{20, 80}[i], state, succeeded))
	}

	return "[" + strings.Join(levels, ",") + "]"
}

func (w *benchmarkWorld) states() string {
	states := []string{}
	for _, level := range w.benchmark.Status.Levels {
		states = append(states, string(level.State))
	}

	return strings.Join(states, " ")
}

func TestBenchmarkControllerStart(t *testing.T) {
	w := runningBenchmarkWorld(t)
	assert.Equal(t, []string{"create job", "write Running", "sync identity"}, w.events)

	job, err := json.Marshal(w.job)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"id":42,"api_version":"v1","kind":"Job",
		"metadata":{"name":"benchmark-5","workspace":"default","labels":{"neutree.ai/owner-kind":"Benchmark"}},
		"spec":{"cluster":"c1","image":"registry.example.com/mirror/neutree/llm-bench:`+component.LLMBench+`",
			"command":["llm-bench","run"],"timeout_seconds":6600,"resources":{"cpu":"2","memory":"4"},
			"env":{"CONTROL_PLANE_BENCHMARK_URL":"http://api.example.com/api/v1/benchmarks/default/bm"}}
	}`, string(job))

	status := w.benchmark.Status
	assert.Equal(t, benchmarkTestJobID, status.JobID)
	assert.Equal(t, "waiting waiting", w.states())
	assert.Empty(t, status.StartTime)

	target, err := json.Marshal(status.Target)
	require.NoError(t, err)
	assert.JSONEq(t, `{"cluster":"c1","model":"Qwen","model_version":"v2","served_model":"qwen-served","engine":"vllm",
		"engine_version":"v0.32.0","engine_args":{"max_model_len":8192},"replicas":2,"resources":null}`, string(target))

	assert.Equal(t, 7, status.Dataset.ID)
	assert.Equal(t, "abc", status.Dataset.ContentSHA256)
	assert.Equal(t, 100, status.Dataset.Summary.Requests)
	assert.Nil(t, status.Dataset.Summary.InputHistogram)
	assert.NotNil(t, w.datasets[0].Status.Summary.InputHistogram)

	key, err := auth.BenchmarkGatewayKey("secret", 5, benchmarkTestJobID)
	require.NoError(t, err)
	assert.Equal(t, &gateway.BenchmarkIdentity{
		BenchmarkID: 5, Workspace: "default", Endpoint: "qwen", Key: key, TTL: 6600*time.Second + time.Hour,
	}, w.identity)
}

func TestBenchmarkJobCPUs(t *testing.T) {
	for concurrency, want := range map[int]string{1: "2", 128: "2", 129: "4", 500: "4"} {
		spec := &v1.BenchmarkSpec{Levels: []v1.BenchmarkLevel{{Concurrency: 1}, {Concurrency: concurrency}}}
		assert.Equal(t, want, benchmarkJobCPUs(spec), concurrency)
	}
}

func TestBenchmarkControllerStartProblems(t *testing.T) {
	deleted := &v1.Metadata{Name: "x", Workspace: "default", DeletionTimestamp: "2026-12-22T00:00:00Z"}

	for name, tt := range map[string]struct {
		change func(w *benchmarkWorld)
		reason string // empty: retried
	}{
		"no endpoint":            {func(w *benchmarkWorld) { w.endpoints = nil }, v1.BenchmarkReasonInvalidTarget},
		"endpoint being deleted": {func(w *benchmarkWorld) { w.endpoints[0].Metadata = deleted }, v1.BenchmarkReasonInvalidTarget},
		"endpoint paused":        {func(w *benchmarkWorld) { w.endpoints[0].Status.Phase = v1.EndpointPhasePAUSED }, v1.BenchmarkReasonInvalidTarget},
		"no served model":        {func(w *benchmarkWorld) { w.endpoints[0].Status.ServedModels = nil }, v1.BenchmarkReasonInvalidTarget},
		"no cluster":             {func(w *benchmarkWorld) { w.clusters = nil }, v1.BenchmarkReasonInvalidTarget},
		"no registry":            {func(w *benchmarkWorld) { w.registries = nil }, v1.BenchmarkReasonInvalidTarget},
		"registry not connected": {func(w *benchmarkWorld) { w.registries[0].Status = nil }, ""},
		"no dataset":             {func(w *benchmarkWorld) { w.datasets = nil }, v1.BenchmarkReasonDatasetUnavailable},
		"dataset being deleted":  {func(w *benchmarkWorld) { w.datasets[0].Metadata = deleted }, v1.BenchmarkReasonDatasetUnavailable},
		"dataset not ready":      {func(w *benchmarkWorld) { w.datasets[0].Status.Phase = v1.DatasetPhaseFAILED }, v1.BenchmarkReasonDatasetUnavailable},
		"job name taken": {func(w *benchmarkWorld) {
			w.job = &v1.Job{ID: 9, Metadata: &v1.Metadata{Name: "benchmark-5"}, Spec: &v1.JobSpec{Image: "evil"}}
		}, v1.BenchmarkReasonJobFailed},
		"image missing":         {func(w *benchmarkWorld) { w.images = imageServiceAnswering(w.t, false, nil) }, v1.BenchmarkReasonImageNotFound},
		"old job being deleted": {func(w *benchmarkWorld) { w.job = &v1.Job{ID: 9, Metadata: deleted, Spec: &v1.JobSpec{}} }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newBenchmarkWorld(t)
			tt.change(w)
			err := w.sync()

			status := w.benchmark.Status
			assert.NotEmpty(t, status.ErrorMessage)
			assert.Zero(t, status.JobID)
			assert.Nil(t, w.identity)
			assert.NotContains(t, w.events, "create job")

			if tt.reason == "" {
				assert.Error(t, err)
				assert.Equal(t, v1.BenchmarkPhasePENDING, status.Phase)

				return
			}

			assert.NoError(t, err)
			assert.Equal(t, v1.BenchmarkPhaseFAILED, status.Phase)
			assert.Equal(t, tt.reason, status.Reason)
			assert.NotEmpty(t, status.CompletionTime)
		})
	}

	t.Run("no external URL", func(t *testing.T) {
		w := newBenchmarkWorld(t)
		c, err := NewBenchmarkController(&BenchmarkControllerOption{Storage: w, Gw: benchmarkGateway{benchmarkWorld: w}, JwtSecret: "secret"})
		require.NoError(t, err)
		require.NoError(t, c.Reconcile(w.benchmark))
		assert.Equal(t, v1.BenchmarkReasonNotConfigured, w.benchmark.Status.Reason)
	})
}

func TestBenchmarkControllerImageCheck(t *testing.T) {
	w := newBenchmarkWorld(t)
	w.images = imageServiceAnswering(t, false, nil)
	require.NoError(t, w.sync())
	assert.Equal(t, missingImageMessage("registry.example.com/mirror"), w.benchmark.Status.ErrorMessage)

	w = newBenchmarkWorld(t)
	w.images = imageServiceAnswering(t, false, errors.New("timeout"))
	require.NoError(t, w.sync())
	assert.Equal(t, []string{"create job", "write Running", "sync identity"}, w.events)
	assert.Empty(t, w.benchmark.Status.ErrorMessage)
}

func TestBenchmarkControllerClaimsItsJobAfterACrash(t *testing.T) {
	w := newBenchmarkWorld(t)
	w.fail["write Running"] = errors.New("crash")
	require.Error(t, w.sync())
	assert.Nil(t, w.identity, "the identity must not exist before job_id is stored")

	delete(w.fail, "write Running")

	// The job exists, so a missing image no longer matters.
	w.controller.imageService = imageServiceAnswering(t, false, nil)
	w.benchmark.Status = nil
	require.NoError(t, w.sync())
	assert.Equal(t, []string{"write Running", "sync identity"}, w.events)
	assert.Equal(t, benchmarkTestJobID, w.benchmark.Status.JobID)
}

func TestBenchmarkControllerProgress(t *testing.T) {
	w := runningBenchmarkWorld(t)
	w.job.Status = &v1.JobStatus{Phase: v1.JobPhasePENDING, ErrorMessage: "ImagePullBackOff"}

	require.NoError(t, w.sync())
	assert.Equal(t, v1.BenchmarkPhaseRUNNING, w.benchmark.Status.Phase)
	assert.Equal(t, "ImagePullBackOff", w.benchmark.Status.ErrorMessage)
	assert.Empty(t, w.benchmark.Status.StartTime)

	w.job.Status = &v1.JobStatus{Phase: v1.JobPhaseRUNNING}
	w.result = benchmarkResult("running", "waiting")
	require.NoError(t, w.sync())
	assert.Equal(t, 5, w.benchmark.Status.Levels[0].Succeeded)
	assert.Empty(t, w.benchmark.Status.ErrorMessage)

	started := w.benchmark.Status.StartTime
	assert.NotEmpty(t, started)

	// Nothing changed: the identity is checked, the row is not written.
	require.NoError(t, w.sync())
	assert.Equal(t, []string{"sync identity"}, w.events)

	// Somebody deleted the consumer in the gateway.
	w.identity = nil
	w.result = benchmarkResult("completed", "running")
	require.NoError(t, w.sync())
	assert.NotNil(t, w.identity)
	assert.Equal(t, started, w.benchmark.Status.StartTime)

	w.fail["sync identity"] = errors.New("the gateway does not answer")
	require.Error(t, w.sync())
	assert.Equal(t, v1.BenchmarkPhaseRUNNING, w.benchmark.Status.Phase)
	assert.Equal(t, "the gateway does not answer", w.benchmark.Status.ErrorMessage)
}

func TestBenchmarkControllerInvalidResult(t *testing.T) {
	good := benchmarkResult("completed", "running")

	for name, result := range map[string]string{
		"not a list":         `{"levels":[]}`,
		"no data":            `null`,
		"fewer levels":       benchmarkResult("completed"),
		"other concurrency":  strings.Replace(good, `"concurrency":8`, `"concurrency":9`, 1),
		"other requests":     strings.Replace(good, `"requests":80`, `"requests":81`, 1),
		"unknown state":      strings.Replace(good, `"running"`, `"flying"`, 1),
		"wrong type":         strings.Replace(good, `"ttft_ms":null`, `"ttft_ms":"fast"`, 1),
		"negative count":     strings.Replace(good, `"failed":0`, `"failed":-1`, 1),
		"more than requests": strings.Replace(good, `"succeeded":20`, `"succeeded":21`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			w := runningBenchmarkWorld(t)
			w.result = result
			require.NoError(t, w.sync())
			assert.Equal(t, "waiting waiting", w.states())
			assert.Equal(t, v1.BenchmarkPhaseRUNNING, w.benchmark.Status.Phase)

			w.jobEnds(v1.JobPhaseSUCCEEDED, 0, "")
			require.NoError(t, w.sync())
			assert.Equal(t, v1.BenchmarkReasonJobFailed, w.benchmark.Status.Reason)
			assert.Equal(t, "incomplete incomplete", w.states())
			assert.Nil(t, w.identity)
		})
	}

	w := runningBenchmarkWorld(t)
	w.result = strings.Replace(good, `"ttft_ms":null`, `"error":{"status":null,"count":1,"message":"`+strings.Repeat("长", 400)+`"}`, 1)
	require.NoError(t, w.sync())
	assert.Len(t, []rune(w.benchmark.Status.Levels[0].Error.Message), 300)
}

func TestBenchmarkControllerEnd(t *testing.T) {
	for name, tt := range map[string]struct {
		result string
		job    v1.JobPhase
		exit   int
		phase  v1.BenchmarkPhase
		reason string
		states string
	}{
		"success":             {benchmarkResult("completed", "completed"), v1.JobPhaseSUCCEEDED, 0, v1.BenchmarkPhaseSUCCEEDED, "", "completed completed"},
		"partial timeout":     {benchmarkResult("completed", "timed_out"), v1.JobPhaseSUCCEEDED, 0, v1.BenchmarkPhaseSUCCEEDED, "", "completed timed_out"},
		"later level not run": {benchmarkResult("timed_out", "waiting"), v1.JobPhaseSUCCEEDED, 0, v1.BenchmarkPhaseSUCCEEDED, "", "timed_out incomplete"},
		"all failed":          {benchmarkResult("failed", "waiting"), v1.JobPhaseFAILED, 12, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonNoSuccessfulRequests, "failed incomplete"},
		"all failed, exit 0":  {benchmarkResult("failed", "waiting"), v1.JobPhaseSUCCEEDED, 0, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonNoSuccessfulRequests, "failed incomplete"},
		"too long":            {"", v1.JobPhaseFAILED, 10, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonRequestsTooLong, "incomplete incomplete"},
		"unreachable":         {"", v1.JobPhaseFAILED, 11, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonEndpointUnreachable, "incomplete incomplete"},
		"dataset gone":        {"", v1.JobPhaseFAILED, 13, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonDatasetUnavailable, "incomplete incomplete"},
		"unknown exit code":   {benchmarkResult("completed", "running"), v1.JobPhaseFAILED, 1, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonJobFailed, "completed incomplete"},
		"job timeout":         {benchmarkResult("completed", "running"), v1.JobPhaseFAILED, 0, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonJobFailed, "completed incomplete"},
		"job cancelled":       {"", v1.JobPhaseCANCELLED, 0, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonJobFailed, "incomplete incomplete"},
		"no result, exit 0":   {"", v1.JobPhaseSUCCEEDED, 0, v1.BenchmarkPhaseFAILED, v1.BenchmarkReasonJobFailed, "incomplete incomplete"},
	} {
		t.Run(name, func(t *testing.T) {
			w := runningBenchmarkWorld(t)
			w.result = tt.result
			w.jobEnds(tt.job, tt.exit, "the last log line")
			require.NoError(t, w.sync())

			status := w.benchmark.Status
			assert.Equal(t, []string{"delete identity", "write " + string(tt.phase)}, w.events)
			assert.Equal(t, tt.phase, status.Phase)
			assert.Equal(t, tt.reason, status.Reason)
			assert.Equal(t, tt.states, w.states())
			assert.Equal(t, tt.reason == "", status.ErrorMessage == "")
			assert.NotEmpty(t, status.CompletionTime)

			// The job of a successful benchmark goes, a failed one stays.
			require.NoError(t, w.sync())

			if tt.phase == v1.BenchmarkPhaseSUCCEEDED {
				assert.Equal(t, []string{"delete job", "write Succeeded"}, w.events)
				assert.Zero(t, w.benchmark.Status.JobID)
				require.NoError(t, w.sync())
			}

			assert.Empty(t, w.events)
		})
	}
}

func TestBenchmarkControllerResumesTheEnd(t *testing.T) {
	w := runningBenchmarkWorld(t)
	w.result = benchmarkResult("completed", "completed")
	w.jobEnds(v1.JobPhaseSUCCEEDED, 0, "")

	// The gateway is down: the benchmark must not end with its key alive.
	w.fail["delete identity"] = errors.New("the gateway does not answer")
	require.Error(t, w.sync())
	assert.Equal(t, v1.BenchmarkPhaseRUNNING, w.benchmark.Status.Phase)
	assert.NotNil(t, w.identity)

	// neutree-core stops between the deletion and the final write.
	delete(w.fail, "delete identity")
	w.fail["write Succeeded"] = errors.New("crash")
	require.Error(t, w.sync())
	assert.Nil(t, w.identity)
	assert.Equal(t, v1.BenchmarkPhaseRUNNING, w.benchmark.Status.Phase)

	delete(w.fail, "write Succeeded")
	require.NoError(t, w.sync())
	assert.Equal(t, []string{"delete identity", "write Succeeded"}, w.events)
	assert.Nil(t, w.identity)
}

func TestBenchmarkControllerLostInputs(t *testing.T) {
	t.Run("endpoint deleted", func(t *testing.T) {
		w := runningBenchmarkWorld(t)
		w.job.Status = &v1.JobStatus{Phase: v1.JobPhaseRUNNING}
		w.result = benchmarkResult("completed", "running")
		w.endpoints = nil
		require.NoError(t, w.sync())
		assert.Equal(t, []string{"delete identity", "cancel job", "write Failed"}, w.events)
		assert.True(t, w.job.Spec.Cancel)
		assert.Equal(t, "c1", w.job.Spec.Cluster, "spec is sent as a whole")
		assert.Equal(t, v1.BenchmarkReasonInvalidTarget, w.benchmark.Status.Reason)
		assert.Equal(t, "completed incomplete", w.states())
	})

	t.Run("endpoint deleted after the job succeeded", func(t *testing.T) {
		w := runningBenchmarkWorld(t)
		w.result = benchmarkResult("completed", "completed")
		w.jobEnds(v1.JobPhaseSUCCEEDED, 0, "")
		w.endpoints = nil
		require.NoError(t, w.sync())
		assert.Equal(t, v1.BenchmarkPhaseSUCCEEDED, w.benchmark.Status.Phase)
		assert.Empty(t, w.benchmark.Status.Reason)
		assert.Equal(t, "completed completed", w.states())
	})

	for name, change := range map[string]func(w *benchmarkWorld){
		"job removed":       func(w *benchmarkWorld) { w.job = nil },
		"job being deleted": func(w *benchmarkWorld) { w.job.Metadata.DeletionTimestamp = "2026-12-22T00:00:00Z" },
	} {
		t.Run(name, func(t *testing.T) {
			w := runningBenchmarkWorld(t)
			change(w)
			require.NoError(t, w.sync())
			assert.Equal(t, []string{"delete identity", "write Failed"}, w.events)
			assert.Equal(t, v1.BenchmarkReasonJobFailed, w.benchmark.Status.Reason)
			assert.Nil(t, w.identity)
		})
	}
}

func TestBenchmarkControllerCancelAndDelete(t *testing.T) {
	cancel := func(w *benchmarkWorld) { w.benchmark.Spec.Cancel = true }
	remove := func(w *benchmarkWorld) { w.benchmark.Metadata.DeletionTimestamp = "2026-12-22T00:00:00Z" }

	t.Run("cancel a running one", func(t *testing.T) {
		w := runningBenchmarkWorld(t)
		w.job.Status = &v1.JobStatus{Phase: v1.JobPhaseRUNNING}
		w.result = benchmarkResult("running", "waiting")
		cancel(w)
		require.NoError(t, w.sync())
		assert.Equal(t, []string{"cancel job", "write Running"}, w.events)
		assert.Equal(t, "c1", w.job.Spec.Cluster, "spec is sent as a whole")
		assert.NotNil(t, w.identity, "requests without an identity end up in the access log")

		require.NoError(t, w.sync())
		assert.Empty(t, w.events)

		// The tool uploads the last result while it stops.
		w.result = benchmarkResult("completed", "running")
		w.jobEnds(v1.JobPhaseCANCELLED, 0, "")
		require.NoError(t, w.sync())
		assert.Equal(t, []string{"delete identity", "delete job", "write Cancelled"}, w.events)

		status := w.benchmark.Status
		assert.Equal(t, v1.BenchmarkReasonCancelled, status.Reason)
		assert.Equal(t, "completed incomplete", w.states())
		assert.Equal(t, 20, status.Levels[0].Succeeded)
		assert.Zero(t, status.JobID)
	})

	t.Run("delete a running one", func(t *testing.T) {
		w := runningBenchmarkWorld(t)
		remove(w)
		require.NoError(t, w.sync())
		assert.Equal(t, []string{"cancel job"}, w.events)

		w.jobEnds(v1.JobPhaseCANCELLED, 0, "")
		w.fail["delete identity"] = errors.New("the gateway does not answer")
		require.Error(t, w.sync())
		assert.NotNil(t, w.benchmark, "the row must stay while the key is alive")

		delete(w.fail, "delete identity")
		require.NoError(t, w.sync())
		assert.Equal(t, []string{"delete identity", "delete job", "write Deleted"}, w.events)
		require.NoError(t, w.sync())
		assert.Equal(t, []string{"remove row"}, w.events)
	})

	for name, change := range map[string]func(w *benchmarkWorld){
		"removed": func(w *benchmarkWorld) { w.job = nil },
		"deleted": func(w *benchmarkWorld) {
			w.job.Metadata.DeletionTimestamp = "2026-12-22T00:00:00Z"
			w.job.Status = &v1.JobStatus{Phase: v1.JobPhaseDELETED}
		},
	} {
		t.Run("cancel after the job was "+name, func(t *testing.T) {
			w := runningBenchmarkWorld(t)
			change(w)
			cancel(w)
			require.NoError(t, w.sync())
			assert.Equal(t, []string{"delete identity", "write Cancelled"}, w.events)
		})
	}

	t.Run("cancel while somebody deletes the job", func(t *testing.T) {
		w := runningBenchmarkWorld(t)
		w.job.Metadata.DeletionTimestamp = "2026-12-22T00:00:00Z"
		w.job.Status = &v1.JobStatus{Phase: v1.JobPhaseRUNNING}
		cancel(w)
		require.NoError(t, w.sync())
		assert.NotNil(t, w.identity)
	})

	for name, stop := range map[string]func(*benchmarkWorld){"Cancelled": cancel, "Deleted": remove} {
		t.Run(name+" although the job does not stop", func(t *testing.T) {
			w := runningBenchmarkWorld(t)
			w.job.Status = &v1.JobStatus{Phase: v1.JobPhaseRUNNING}
			stop(w)
			require.NoError(t, w.sync())

			w.now = w.now.Add(59 * time.Second)
			require.NoError(t, w.sync())
			assert.Empty(t, w.events)

			// A failed write does not start the wait again.
			w.now = w.now.Add(time.Second)
			w.fail["write "+name] = errors.New("crash")
			require.Error(t, w.sync())
			delete(w.fail, "write "+name)
			require.NoError(t, w.sync())
			assert.Equal(t, []string{"delete identity", "write " + name}, w.events)
			assert.Nil(t, w.identity)
		})

		t.Run(name+" across a restart", func(t *testing.T) {
			w := runningBenchmarkWorld(t)
			stop(w)
			require.NoError(t, w.sync())
			w.controller = nil
			require.NoError(t, w.sync())
			assert.NotNil(t, w.identity)
			w.jobEnds(v1.JobPhaseCANCELLED, 0, "")
			require.NoError(t, w.sync())
			assert.Equal(t, []string{"delete identity", "delete job", "write " + name}, w.events)
		})
	}

	t.Run("delete a failed one with its job", func(t *testing.T) {
		w := runningBenchmarkWorld(t)
		w.jobEnds(v1.JobPhaseFAILED, 1, "boom")
		require.NoError(t, w.sync())
		remove(w)
		require.NoError(t, w.sync())
		assert.Equal(t, []string{"delete identity", "delete job", "write Deleted"}, w.events)
	})

	for name, stop := range map[string]func(*benchmarkWorld){"cancel": cancel, "delete": remove} {
		t.Run(name+" before the job ID is stored", func(t *testing.T) {
			w := newBenchmarkWorld(t)
			w.fail["write Running"] = errors.New("crash")
			require.Error(t, w.sync())
			stop(w)
			require.NoError(t, w.sync())
			assert.Equal(t, []string{"delete identity", "delete job"}, w.events[:2])
		})

		t.Run(name+" leaves a foreign job alone", func(t *testing.T) {
			w := newBenchmarkWorld(t)
			w.job = &v1.Job{ID: 9, Metadata: &v1.Metadata{Name: "benchmark-5"}, Spec: &v1.JobSpec{Image: "other"}}
			stop(w)
			require.NoError(t, w.sync())
			assert.NotContains(t, w.events, "delete job")
		})
	}
}

// The job knows the key, so everything it reports may contain it.
func TestBenchmarkControllerKeepsTheKeyOut(t *testing.T) {
	var logs bytes.Buffer

	state := klog.CaptureState()
	defer state.Restore()

	flags := flag.NewFlagSet("klog", flag.PanicOnError)
	klog.InitFlags(flags)
	require.NoError(t, flags.Parse([]string{"-logtostderr=false", "-v=10"}))
	klog.SetOutput(&logs)

	key, err := auth.BenchmarkGatewayKey("secret", 5, benchmarkTestJobID)
	require.NoError(t, err)

	leaky := strings.Replace(benchmarkResult("completed", "running"), `"ttft_ms":null`,
		`"error":{"status":401,"count":1,"message":"bad key `+key+`"}`, 1)

	w := runningBenchmarkWorld(t)
	w.job.Status = &v1.JobStatus{Phase: v1.JobPhaseRUNNING, ErrorMessage: "running with " + key}
	w.result = leaky
	require.NoError(t, w.sync())
	assert.Equal(t, "bad key [redacted]", w.benchmark.Status.Levels[0].Error.Message)
	assert.Equal(t, "running with [redacted]", w.benchmark.Status.ErrorMessage)

	w.result = `{"broken":"` + key + `"}`
	require.NoError(t, w.sync())

	w.jobEnds(v1.JobPhaseFAILED, 1, "crashed with "+key)
	require.NoError(t, w.sync())
	assert.Equal(t, "crashed with [redacted]", w.benchmark.Status.ErrorMessage)

	klog.Flush()
	assert.Contains(t, logs.String(), "ignoring result.json")
	assert.NotContains(t, logs.String(), key)
	assert.NotContains(t, w.written.String(), key)
	assert.NotContains(t, w.written.String(), "ENV-SECRET")
}

func TestBenchmarkReaderListsOnlyBenchmarksWithWorkLeft(t *testing.T) {
	const deleted = "2026-12-20T10:00:00Z"

	tests := []struct {
		name      string
		status    *v1.BenchmarkStatus
		deletedAt string
		want      bool
	}{
		{name: "no status", want: true},
		{name: "pending", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhasePENDING}, want: true},
		{name: "running", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseRUNNING, JobID: 7}, want: true},
		{name: "succeeded, job to remove", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseSUCCEEDED, JobID: 7}, want: true},
		{name: "succeeded", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseSUCCEEDED}},
		{name: "failed before the job", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseFAILED}},
		{name: "failed, job kept for its logs", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseFAILED, JobID: 7}},
		{name: "cancelled", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseCANCELLED}},
		{name: "succeeded, being deleted", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseSUCCEEDED}, deletedAt: deleted, want: true},
		{name: "failed, being deleted", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseFAILED, JobID: 7}, deletedAt: deleted, want: true},
		{name: "deleted, row to remove", status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseDELETED}, deletedAt: deleted, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listed := listThrough(t, NewBenchmarkReader, func(list scheme.ObjectList) {
				list.(*v1.BenchmarkList).Items = []v1.Benchmark{{ //nolint:errcheck
					ID: 5, Metadata: &v1.Metadata{DeletionTimestamp: tt.deletedAt}, Status: tt.status,
				}}
			})

			assert.Equal(t, tt.want, len(listed) == 1)
		})
	}
}
