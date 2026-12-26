package proxies

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
	storageMocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

const jobCreateBody = `{
	"api_version": "v1", "kind": "Job",
	"metadata": {"name": "j1", "workspace": "default"},
	"spec": {"cluster": "c1", "image": "busybox", "command": ["echo", "hi"]}
}`

const storedJobSpec = `{
	"cluster": "c1", "image": "busybox", "command": ["sh", "-c", "echo 'a b'"],
	"env": {"A": "1"}, "resources": {"cpu": "2"}, "timeout_seconds": 60
}`

func storedJob(cancel bool) v1.Job {
	timeout := 60
	cpu := "2"

	return v1.Job{
		Metadata: &v1.Metadata{Name: "j1", Workspace: "default"},
		Spec: &v1.JobSpec{
			Cluster:        "c1",
			Image:          "busybox",
			Command:        []string{"sh", "-c", "echo 'a b'"},
			Env:            map[string]string{"A": "1"},
			Resources:      &v1.ResourceSpec{CPU: &cpu},
			TimeoutSeconds: &timeout,
			Cancel:         cancel,
		},
	}
}

// serveJobLookup stands in for PostgREST when the validator reads a PATCH
// target as the caller. status 0 means 200 with jobs as the body.
func serveJobLookup(t *testing.T, jobs []v1.Job, status int) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/"+storage.JOB_TABLE, r.URL.Path)
		assert.Equal(t, "eq.1", r.URL.Query().Get("id"))

		if status != 0 {
			w.WriteHeader(status)
			return
		}

		if jobs == nil {
			jobs = []v1.Job{}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jobs)
	}))
	t.Cleanup(server.Close)

	return server.URL
}

// runJobValidation sends one request through validateJob and reports the
// response and whether the downstream handler ran.
func runJobValidation(t *testing.T, lookupURL, method, target, body string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	reached := false
	router := gin.New()
	router.Handle(method, "/jobs", validateJob(lookupURL), func(c *gin.Context) {
		reached = true

		forwarded, err := io.ReadAll(c.Request.Body)
		assert.NoError(t, err)
		assert.Equal(t, body, string(forwarded))
		c.Status(http.StatusNoContent)
	})

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(method, target, strings.NewReader(body)))

	return recorder, reached
}

func TestValidateJobCreate(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		cluster     []v1.Cluster
		lookup      bool
		lookupFails bool
		wantCode    string
		wantHint    string
		wantOK      bool
	}{
		{
			name: "valid", body: jobCreateBody, cluster: []v1.Cluster{{}}, lookup: true, wantOK: true,
		},
		{
			name:     "missing spec",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}}`,
			wantCode: "10341", wantHint: "spec is required",
		},
		{
			name:     "missing cluster",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"image": "i", "command": ["x"]}}`,
			wantCode: "10341", wantHint: "spec.cluster",
		},
		{
			name:     "missing image",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"cluster": "c1", "command": ["x"]}}`,
			wantCode: "10341", wantHint: "spec.image",
		},
		{
			name:     "missing command",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"cluster": "c1", "image": "i"}}`,
			wantCode: "10341", wantHint: "spec.command",
		},
		{
			name:     "empty command",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"cluster": "c1", "image": "i", "command": []}}`,
			wantCode: "10341", wantHint: "spec.command",
		},
		{
			name:     "invalid image",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"cluster": "c1", "image": "a b", "command": ["x"]}}`,
			wantCode: "10341", wantHint: "spec.image",
		},
		{
			name:     "invalid env name",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"cluster": "c1", "image": "i", "command": ["x"], "env": {"A-B": "1"}}}`,
			wantCode: "10341", wantHint: "A-B",
		},
		{
			name: "any env value",
			body: `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"cluster": "c1", "image": "reg.example.com:5000/a/b:v1",
				"command": ["x"], "env": {"A_1": "it's $HOME\n中文"}}}`,
			cluster: []v1.Cluster{{}}, lookup: true, wantOK: true,
		},
		{
			name:     "zero timeout",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"cluster": "c1", "image": "i", "command": ["x"], "timeout_seconds": 0}}`,
			wantCode: "10341", wantHint: "spec.timeout_seconds",
		},
		{
			name:     "negative timeout",
			body:     `{"metadata": {"name": "j1", "workspace": "default"}, "spec": {"cluster": "c1", "image": "i", "command": ["x"], "timeout_seconds": -5}}`,
			wantCode: "10341", wantHint: "spec.timeout_seconds",
		},
		{
			name:     "cluster not in workspace",
			body:     jobCreateBody,
			lookup:   true,
			wantCode: "10342", wantHint: "default/c1",
		},
		{
			name: "cluster lookup failure", body: jobCreateBody, lookup: true, lookupFails: true,
			wantCode: "500",
		},
		{
			name: "malformed JSON", body: `{`, wantCode: "10340",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookups := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				lookups++

				assert.Equal(t, "/"+storage.CLUSTERS_TABLE, r.URL.Path)
				assert.Equal(t, `eq."c1"`, r.URL.Query().Get("metadata->name"))
				assert.Equal(t, `eq."default"`, r.URL.Query().Get("metadata->workspace"))

				if tt.lookupFails {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}

				_ = json.NewEncoder(w).Encode(tt.cluster)
			}))
			defer server.Close()

			recorder, reached := runJobValidation(t, server.URL, http.MethodPost, "/jobs", tt.body)

			assert.Equal(t, tt.wantOK, reached)
			assert.Equal(t, tt.lookup, lookups == 1)

			if tt.wantOK {
				assert.Equal(t, http.StatusNoContent, recorder.Code)
				return
			}

			assert.Contains(t, recorder.Body.String(), `"code":"`+tt.wantCode+`"`)
			assert.Contains(t, recorder.Body.String(), tt.wantHint)
		})
	}
}

func TestValidateJobPatch(t *testing.T) {
	const target = "/jobs?id=eq.1"

	tests := []struct {
		name     string
		stored   v1.Job
		body     string
		wantCode string
		wantHint string
	}{
		{
			name:   "cancel false to true with complete spec",
			stored: storedJob(false),
			body:   `{"spec": ` + strings.TrimSuffix(storedJobSpec, "\n}") + `, "cancel": true}}`,
		},
		{
			name:   "cancel already true stays true",
			stored: storedJob(true),
			body:   `{"spec": ` + strings.TrimSuffix(storedJobSpec, "\n}") + `, "cancel": true}}`,
		},
		{
			name:   "unchanged spec with cancel false",
			stored: storedJob(false),
			body:   `{"spec": ` + storedJobSpec + `}`,
		},
		{
			name:     "cancel true to false",
			stored:   storedJob(true),
			body:     `{"spec": ` + storedJobSpec + `}`,
			wantCode: "10345",
		},
		{
			name:     "partial spec with only cancel",
			stored:   storedJob(false),
			body:     `{"spec": {"cancel": true}}`,
			wantCode: "10343", wantHint: "spec.cluster",
		},
		{
			name:     "spec missing command",
			stored:   storedJob(false),
			body:     `{"spec": {"cluster": "c1", "image": "busybox", "env": {"A": "1"}, "resources": {"cpu": "2"}, "timeout_seconds": 60, "cancel": true}}`,
			wantCode: "10343", wantHint: "spec.command",
		},
		{
			name:     "spec missing env",
			stored:   storedJob(false),
			body:     `{"spec": {"cluster": "c1", "image": "busybox", "command": ["sh", "-c", "echo 'a b'"], "resources": {"cpu": "2"}, "timeout_seconds": 60}}`,
			wantCode: "10343", wantHint: "spec.env",
		},
		{
			name:     "spec missing timeout",
			stored:   storedJob(false),
			body:     `{"spec": {"cluster": "c1", "image": "busybox", "command": ["sh", "-c", "echo 'a b'"], "env": {"A": "1"}, "resources": {"cpu": "2"}}}`,
			wantCode: "10343", wantHint: "spec.timeout_seconds",
		},
		{
			name:     "changed image",
			stored:   storedJob(false),
			body:     `{"spec": {"cluster": "c1", "image": "other", "command": ["sh", "-c", "echo 'a b'"], "env": {"A": "1"}, "resources": {"cpu": "2"}, "timeout_seconds": 60}}`,
			wantCode: "10343", wantHint: "spec.image",
		},
		{
			name:     "changed cluster",
			stored:   storedJob(false),
			body:     `{"spec": {"cluster": "c2", "image": "busybox", "command": ["sh", "-c", "echo 'a b'"], "env": {"A": "1"}, "resources": {"cpu": "2"}, "timeout_seconds": 60}}`,
			wantCode: "10343", wantHint: "spec.cluster",
		},
		{
			name:     "changed resources",
			stored:   storedJob(false),
			body:     `{"spec": {"cluster": "c1", "image": "busybox", "command": ["sh", "-c", "echo 'a b'"], "env": {"A": "1"}, "resources": {"cpu": "4"}, "timeout_seconds": 60}}`,
			wantCode: "10343", wantHint: "spec.resources",
		},
		{
			name:     "null spec",
			stored:   storedJob(false),
			body:     `{"spec": null}`,
			wantCode: "10343",
		},
		{
			name:   "metadata only patch skips spec checks",
			stored: storedJob(false),
			body:   `{"metadata": {"name": "j1", "workspace": "default", "labels": {"a": "b"}}}`,
		},
		{
			name:   "status only patch is not checked",
			stored: storedJob(false),
			body:   `{"status": {"phase": "Running"}}`,
		},
		{
			name:   "soft delete skips spec checks",
			stored: storedJob(false),
			body:   `{"metadata": {"name": "j1", "workspace": "default", "deletion_timestamp": "2026-11-28T00:00:00Z"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookupURL := ""
			if strings.Contains(tt.body, `"spec"`) {
				lookupURL = serveJobLookup(t, []v1.Job{tt.stored}, 0)
			}

			recorder, reached := runJobValidation(t, lookupURL, http.MethodPatch, target, tt.body)

			if tt.wantCode == "" {
				assert.True(t, reached, recorder.Body.String())
				assert.Equal(t, http.StatusNoContent, recorder.Code)

				return
			}

			assert.False(t, reached)
			assert.Equal(t, http.StatusBadRequest, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"`+tt.wantCode+`"`)
			assert.Contains(t, recorder.Body.String(), tt.wantHint)
		})
	}
}

func TestValidateJobPatchTarget(t *testing.T) {
	t.Run("no filters", func(t *testing.T) {
		recorder, reached := runJobValidation(t, "", http.MethodPatch, "/jobs", `{"spec": `+storedJobSpec+`}`)

		assert.False(t, reached)
		assert.Contains(t, recorder.Body.String(), `"code":"10344"`)
	})

	t.Run("no filters on a soft delete", func(t *testing.T) {
		recorder, reached := runJobValidation(t, "", http.MethodPatch, "/jobs",
			`{"metadata": {"name": "j1", "workspace": "default", "deletion_timestamp": "2026-11-28T00:00:00Z"}}`)

		assert.False(t, reached)
		assert.Contains(t, recorder.Body.String(), `"code":"10344"`)
	})

	t.Run("not found", func(t *testing.T) {
		recorder, reached := runJobValidation(t, serveJobLookup(t, nil, 0), http.MethodPatch, "/jobs?id=eq.1", `{"spec": `+storedJobSpec+`}`)

		assert.False(t, reached)
		assert.Contains(t, recorder.Body.String(), `"code":"10344"`)
	})

	t.Run("storage failure", func(t *testing.T) {
		recorder, reached := runJobValidation(t, serveJobLookup(t, nil, http.StatusServiceUnavailable),
			http.MethodPatch, "/jobs?id=eq.1", `{"spec": `+storedJobSpec+`}`)

		assert.False(t, reached)
		assert.Equal(t, http.StatusBadGateway, recorder.Code)
		assert.Contains(t, recorder.Body.String(), `"code":"`+targetLookupFailedCode+`"`)
	})
}

func TestValidateJobSkipsReads(t *testing.T) {
	recorder, reached := runJobValidation(t, "", http.MethodGet, "/jobs", "")

	assert.True(t, reached)
	assert.Equal(t, http.StatusNoContent, recorder.Code)
}

// A cluster in a workspace the caller cannot see answers exactly like one that
// does not exist, so the response does not tell the caller which it is.
func TestJobPostHiddenClusterLooksMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	post := func(t *testing.T, f *fakeTargetPostgrest, auth int, workspace string) endpointRequestResult {
		t.Helper()

		return f.sendTo(t, RegisterJobRoutes, callerAuths[auth].middlewares, callerAuths[auth].header, http.MethodPost, "/api/v1/jobs",
			`{"metadata":{"name":"j","workspace":"`+workspace+`"},"spec":{"cluster":"c","image":"busybox","command":["true"]}}`)
	}

	for i, auth := range callerAuths {
		t.Run(auth.name, func(t *testing.T) {
			absent := newFakeTargetPostgrest(t)
			absent.addDeployTargets(callerWorkspace)

			present := newFakeTargetPostgrest(t)
			present.addDeployTargets(callerWorkspace)
			present.addDeployTargets(hiddenWorkspace)

			gotAbsent := post(t, absent, i, hiddenWorkspace)
			gotPresent := post(t, present, i, hiddenWorkspace)

			assert.Equal(t, http.StatusBadRequest, gotAbsent.status, gotAbsent.body)
			assert.Contains(t, gotAbsent.body, `"code":"10342"`)
			assert.Contains(t, gotAbsent.body, "cluster "+hiddenWorkspace+"/c not found")
			assert.Equal(t, gotAbsent, gotPresent)
			assert.Zero(t, present.writes, "the write must not be forwarded")
			assert.Zero(t, absent.serviceReads+present.serviceReads, "the cluster must be read as the caller")

			visible := post(t, present, i, callerWorkspace)
			assert.Equal(t, http.StatusCreated, visible.status, visible.body)
			assert.Equal(t, 1, present.writes)
		})
	}
}

// A PATCH carrying the complete spec must reach PostgREST byte for byte: Job
// has no masked fields, so the backfill that can inject empty maps never runs.
func TestJobRoutesForwardCompleteSpecUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := `{"spec":{"cluster":"c1","image":"busybox","command":["sh","-c","echo 'a b'"],` +
		`"env":{"A":"1"},"resources":{"cpu":"2"},"timeout_seconds":60,"cancel":true}}`

	lookup := serveJobLookup(t, []v1.Job{storedJob(false)}, 0)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			resp, err := http.Get(lookup + r.URL.RequestURI())
			assert.NoError(t, err)
			defer resp.Body.Close()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.Copy(w, resp.Body)

			return
		}

		assert.Equal(t, http.MethodPatch, r.Method)
		assert.Equal(t, "/jobs", r.URL.Path)

		forwarded, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, body, string(forwarded))

		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	store := storageMocks.NewMockStorage(t)

	router := gin.New()
	RegisterJobRoutes(router.Group("/api/v1"), nil, &Dependencies{Storage: store, StorageAccessURL: upstream.URL})

	recorder := newCloseNotifyRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPatch, "/api/v1/jobs?id=eq.1", strings.NewReader(body)))

	assert.Equal(t, http.StatusNoContent, recorder.ResponseRecorder.Code)
}

func TestValidateWorkspaceDeletionCountsActiveJobs(t *testing.T) {
	tests := []struct {
		name    string
		jobs    []v1.Job
		wantErr bool
	}{
		{name: "no jobs"},
		{name: "finished jobs", jobs: []v1.Job{{Status: &v1.JobStatus{Phase: v1.JobPhaseSUCCEEDED}}}},
		{name: "running job", jobs: []v1.Job{{Status: &v1.JobStatus{Phase: v1.JobPhaseRUNNING}}}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := storageMocks.NewMockStorage(t)
			store.On("Count", mock.Anything, mock.Anything).Return(0, nil)
			store.On("ListModelRegistry", mock.Anything).Return([]v1.ModelRegistry{}, nil)
			store.On("ListJob", storage.ListOption{
				Filters: []storage.Filter{{Column: "metadata->>workspace", Operator: "eq", Value: "default"}},
			}).Return(tt.jobs, nil)
			store.On("ListDataset", mock.Anything).Return([]v1.Dataset{}, nil)
			store.On("ListBenchmark", mock.Anything).Return([]v1.Benchmark{}, nil)

			err := validateWorkspaceDeletion(store)("default", "default")

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), storage.JOB_TABLE+": 1")

				return
			}

			assert.NoError(t, err)
		})
	}
}
