package proxies

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
	storageMocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

// hiddenWorkspace holds rows the caller of fakeTargetPostgrest cannot see.
const hiddenWorkspace = "b"

// fakeTargetPostgrest stands in for PostgREST with row-level security: reads
// made with the caller's token return only rows in callerWorkspace that match
// the name and workspace filters. It records the writes it receives.
type fakeTargetPostgrest struct {
	t *testing.T

	mu     sync.Mutex
	rows   map[string][]map[string]interface{}
	writes int
	// serviceReads counts lookups that went through the service-role store.
	serviceReads int
}

func newFakeTargetPostgrest(t *testing.T) *fakeTargetPostgrest {
	return &fakeTargetPostgrest{t: t, rows: map[string][]map[string]interface{}{}}
}

func (f *fakeTargetPostgrest) add(table string, obj interface{}) {
	raw, err := json.Marshal(obj)
	require.NoError(f.t, err)

	var row map[string]interface{}
	require.NoError(f.t, json.Unmarshal(raw, &row))

	f.rows[table] = append(f.rows[table], row)
}

// match returns the rows of table whose metadata matches want, a map from
// metadata field to value; rlsWorkspace, when set, hides rows of any other
// workspace.
func (f *fakeTargetPostgrest) match(table string, want map[string]string, rlsWorkspace string) []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()

	matched := []map[string]interface{}{}

	for _, row := range f.rows[table] {
		metadata, _ := row["metadata"].(map[string]interface{})
		if rlsWorkspace != "" && metadata["workspace"] != rlsWorkspace {
			continue
		}

		ok := true

		for field, value := range want {
			if metadata[field] != value {
				ok = false
			}
		}

		if ok {
			matched = append(matched, row)
		}
	}

	return matched
}

// metadataFilter maps a PostgREST or storage filter column on metadata to the
// field it reads.
func metadataFilter(column string) (string, bool) {
	for _, prefix := range []string{"metadata->>", "metadata->"} {
		if strings.HasPrefix(column, prefix) {
			return strings.TrimPrefix(column, prefix), true
		}
	}

	return "", false
}

func filterValue(value string) string {
	if unquoted, err := strconv.Unquote(value); err == nil {
		return unquoted
	}

	return value
}

func (f *fakeTargetPostgrest) serve() *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if auth := r.Header.Get("Authorization"); auth != "Bearer "+callerToken && auth != "Bearer "+sessionJWT {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		table := strings.TrimPrefix(r.URL.Path, "/")

		if r.Method != http.MethodGet {
			_, _ = io.ReadAll(r.Body)
			f.mu.Lock()
			f.writes++
			f.mu.Unlock()
			w.WriteHeader(http.StatusCreated)

			return
		}

		want := map[string]string{}

		for key, values := range r.URL.Query() {
			if key == "select" || key == "limit" {
				continue
			}

			field, ok := metadataFilter(key)
			if !ok || !strings.HasPrefix(values[0], "eq.") {
				f.t.Errorf("unexpected filter %s=%s", key, values[0])
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			want[field] = filterValue(strings.TrimPrefix(values[0], "eq."))
		}

		_ = json.NewEncoder(w).Encode(f.match(table, want, callerWorkspace))
	}))
	f.t.Cleanup(server.Close)

	return server
}

// serviceRoleTargets answers deploy-target lookups the way the service role
// does: without row-level security.
type serviceRoleTargets struct {
	*storageMocks.MockStorage
	fake *fakeTargetPostgrest
}

func (s *serviceRoleTargets) list(table string, option storage.ListOption, out interface{}) error {
	s.fake.mu.Lock()
	s.fake.serviceReads++
	s.fake.mu.Unlock()

	want := map[string]string{}

	for _, filter := range option.Filters {
		if field, ok := metadataFilter(filter.Column); ok {
			want[field] = filterValue(filter.Value)
		}
	}

	raw, err := json.Marshal(s.fake.match(table, want, ""))
	if err != nil {
		return err
	}

	return json.Unmarshal(raw, out)
}

func (s *serviceRoleTargets) ListCluster(option storage.ListOption) ([]v1.Cluster, error) {
	var rows []v1.Cluster
	err := s.list(storage.CLUSTERS_TABLE, option, &rows)

	return rows, err
}

func (s *serviceRoleTargets) ListEngine(option storage.ListOption) ([]v1.Engine, error) {
	var rows []v1.Engine
	err := s.list(storage.ENGINE_TABLE, option, &rows)

	return rows, err
}

func (s *serviceRoleTargets) ListModelRegistry(option storage.ListOption) ([]v1.ModelRegistry, error) {
	var rows []v1.ModelRegistry
	err := s.list(storage.MODEL_REGISTRY_TABLE, option, &rows)

	return rows, err
}

// addDeployTargets adds a cluster "c", the test engine and a model registry
// "hf" to workspace.
func (f *fakeTargetPostgrest) addDeployTargets(workspace string) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	cluster.Metadata = &v1.Metadata{Name: "c", Workspace: workspace}
	f.add(storage.CLUSTERS_TABLE, cluster)

	engine := testEngine()
	engine.Metadata.Workspace = workspace
	f.add(storage.ENGINE_TABLE, engine)

	f.add(storage.MODEL_REGISTRY_TABLE, &v1.ModelRegistry{Metadata: &v1.Metadata{Name: "hf", Workspace: workspace}})
}

type endpointRequestResult struct {
	status int
	body   string
}

func (f *fakeTargetPostgrest) send(
	t *testing.T, middlewares []gin.HandlerFunc, authorization, method, path, body string,
) endpointRequestResult {
	t.Helper()

	return f.sendTo(t, RegisterEndpointRoutes, middlewares, authorization, method, path, body)
}

func (f *fakeTargetPostgrest) sendTo(
	t *testing.T, register func(*gin.RouterGroup, []gin.HandlerFunc, *Dependencies),
	middlewares []gin.HandlerFunc, authorization, method, path, body string,
) endpointRequestResult {
	t.Helper()

	upstream := f.serve()
	deps := &Dependencies{
		StorageAccessURL: upstream.URL,
		Storage:          &serviceRoleTargets{MockStorage: storageMocks.NewMockStorage(t), fake: f},
	}

	router := gin.New()
	register(router.Group("/api/v1"), middlewares, deps)

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", authorization)

	recorder := newCloseNotifyRecorder()
	router.ServeHTTP(recorder, req)

	return endpointRequestResult{status: recorder.ResponseRecorder.Code, body: recorder.Body.String()}
}

const (
	endpointPlainSpec = `"cluster":"c","engine":{"engine":"vllm","version":"v0.1"}`
	endpointModelSpec = endpointPlainSpec + `,"model":{"registry":"hf","name":"m"}`
	endpointGPUSpec   = endpointPlainSpec +
		`,"replicas":{"num":1},"resources":{"gpu":"1","accelerator":{"type":"nvidia_gpu","product":"Tesla-T4"}}`
)

func endpointBody(workspace, spec string) string {
	return `{"metadata":{"name":"x","workspace":"` + workspace + `"},"spec":{` + spec + `}}`
}

// A target in a workspace the caller cannot see answers exactly like one that
// does not exist, so the response does not tell the caller which it is.
func TestEndpointPostHiddenTargetLooksMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	specs := map[string]string{
		"cluster and engine": endpointPlainSpec,
		"model registry":     endpointModelSpec,
		"accelerator":        endpointGPUSpec,
	}

	for _, auth := range callerAuths {
		for name, spec := range specs {
			t.Run(auth.name+"/"+name, func(t *testing.T) {
				body := endpointBody(hiddenWorkspace, spec)

				absent := newFakeTargetPostgrest(t)
				absent.addDeployTargets(callerWorkspace)

				present := newFakeTargetPostgrest(t)
				present.addDeployTargets(callerWorkspace)
				present.addDeployTargets(hiddenWorkspace)

				gotAbsent := absent.send(t, auth.middlewares, auth.header, http.MethodPost, "/api/v1/endpoints", body)
				gotPresent := present.send(t, auth.middlewares, auth.header, http.MethodPost, "/api/v1/endpoints", body)

				assert.Equal(t, http.StatusBadRequest, gotAbsent.status, gotAbsent.body)
				assert.Equal(t, gotAbsent, gotPresent)
				assert.Zero(t, present.writes, "the write must not be forwarded")
				assert.Zero(t, absent.serviceReads+present.serviceReads, "targets must be read as the caller")
			})
		}
	}
}

// A PATCH on a visible endpoint that moves it to a workspace the caller cannot
// see must not resolve the cluster in that workspace either.
func TestEndpointPatchForgedWorkspaceLooksMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const path = "/api/v1/endpoints?metadata->>name=eq.x&metadata->>workspace=eq." + callerWorkspace

	stored := func(f *fakeTargetPostgrest) {
		var endpoint v1.Endpoint
		require.NoError(t, json.Unmarshal([]byte(endpointBody(callerWorkspace, endpointGPUSpec)), &endpoint))
		f.add(storage.ENDPOINT_TABLE, &endpoint)
	}

	// The hidden cluster carries no matching product, so a lookup that reached
	// it would answer with a product error instead of "not found".
	hiddenCluster := clusterWithNVIDIAGPUProduct("Other", 16384, nil)
	hiddenCluster.Metadata = &v1.Metadata{Name: "c", Workspace: hiddenWorkspace}

	for _, auth := range callerAuths {
		t.Run(auth.name, func(t *testing.T) {
			body := endpointBody(hiddenWorkspace, endpointGPUSpec)

			absent := newFakeTargetPostgrest(t)
			absent.addDeployTargets(callerWorkspace)
			stored(absent)

			present := newFakeTargetPostgrest(t)
			present.addDeployTargets(callerWorkspace)
			present.add(storage.CLUSTERS_TABLE, hiddenCluster)
			stored(present)

			gotAbsent := absent.send(t, auth.middlewares, auth.header, http.MethodPatch, path, body)
			gotPresent := present.send(t, auth.middlewares, auth.header, http.MethodPatch, path, body)

			assert.Equal(t, http.StatusBadRequest, gotAbsent.status, gotAbsent.body)
			assert.Contains(t, gotAbsent.body, "cluster "+hiddenWorkspace+"/c not found")
			assert.Equal(t, gotAbsent, gotPresent)
			assert.Zero(t, present.writes)
			assert.Zero(t, absent.serviceReads+present.serviceReads)
		})
	}
}

func TestEndpointValidationInVisibleWorkspace(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name       string
		spec       string
		wantStatus int
		wantCode   string
		wantHint   string
	}{
		{name: "accepts a complete endpoint", spec: endpointGPUSpec, wantStatus: http.StatusCreated},
		{name: "accepts a registry-backed model", spec: endpointModelSpec, wantStatus: http.StatusCreated},
		{
			name:       "reports a missing cluster",
			spec:       `"cluster":"nope","engine":{"engine":"vllm","version":"v0.1"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "10233",
			wantHint:   "cluster a/nope not found",
		},
		{
			name:       "reports a missing engine version",
			spec:       `"cluster":"c","engine":{"engine":"vllm","version":"v9"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "10233",
			wantHint:   "engine a/vllm has no version v9",
		},
		{
			name:       "reports a missing model registry",
			spec:       endpointPlainSpec + `,"model":{"registry":"nope","name":"m"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "10229",
			wantHint:   "model registry a/nope not found",
		},
		{
			name:       "reports a product the cluster does not have",
			spec:       strings.Replace(endpointGPUSpec, "Tesla-T4", "A100", 1),
			wantStatus: http.StatusBadRequest,
			wantCode:   "10230",
		},
	}

	for _, auth := range callerAuths {
		for _, tt := range tests {
			t.Run(auth.name+"/"+tt.name, func(t *testing.T) {
				f := newFakeTargetPostgrest(t)
				f.addDeployTargets(callerWorkspace)

				got := f.send(t, auth.middlewares, auth.header, http.MethodPost, "/api/v1/endpoints",
					endpointBody(callerWorkspace, tt.spec))

				require.Equal(t, tt.wantStatus, got.status, got.body)

				if tt.wantCode != "" {
					assert.Contains(t, got.body, `"code":"`+tt.wantCode+`"`)
				}

				if tt.wantHint != "" {
					assert.Contains(t, got.body, tt.wantHint)
				}

				assert.Equal(t, tt.wantStatus == http.StatusCreated, f.writes == 1)
				assert.Zero(t, f.serviceReads)
			})
		}
	}
}

func TestCallerTargetsReadsAClusterOnce(t *testing.T) {
	var reads int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads++

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/endpoints", nil)

	store := &callerTargets{c: c, storageURL: server.URL}
	option := storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->name", Operator: "eq", Value: `"c"`},
		{Column: "metadata->workspace", Operator: "eq", Value: `"a"`},
	}}

	for i := 0; i < 3; i++ {
		_, err := store.ListCluster(option)
		require.NoError(t, err)
	}

	assert.Equal(t, 1, reads)
}
