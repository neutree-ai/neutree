package controllers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/component"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func accessLogDataset(phase v1.DatasetPhase, jobID int) *v1.Dataset {
	maxRequests := 200
	ds := &v1.Dataset{
		ID:       5,
		Metadata: &v1.Metadata{Name: "peak", Workspace: "ws"},
		Spec: &v1.DatasetSpec{SourceType: v1.DatasetSourceAccessLog, AccessLog: &v1.DatasetAccessLog{
			EndpointType: v1.DatasetEndpointTypeEndpoint, Endpoint: "qwen",
			StartTime: "2026-12-20T01:00:00Z", EndTime: "2026-12-20T02:00:00Z", MaxRequests: &maxRequests,
		}},
	}

	if phase != "" {
		ds.Status = &v1.DatasetStatus{Phase: phase, JobID: jobID}
	}

	return ds
}

func newBuildController(t *testing.T) (*DatasetController, *storagemocks.MockStorage) {
	t.Helper()

	c, store := newTestDatasetController(t)
	c.apiExternalURL = "https://cp.example.com"
	c.imageService = imageServiceAnswering(t, true, nil)

	return c, store
}

func expectSource(store *storagemocks.MockStorage, registryPhase v1.ImageRegistryPhase) {
	store.On("ListEndpoint", byWorkspaceName("ws", "qwen")).Return([]v1.Endpoint{{Spec: &v1.EndpointSpec{Cluster: "k8s"}}}, nil).Maybe()
	store.On("ListCluster", byWorkspaceName("ws", "k8s")).Return([]v1.Cluster{{Spec: &v1.ClusterSpec{ImageRegistry: "reg"}}}, nil).Maybe()
	store.On("ListImageRegistry", byWorkspaceName("ws", "reg")).Return([]v1.ImageRegistry{{
		Spec:   &v1.ImageRegistrySpec{URL: "https://registry.example.com", Repository: "team"},
		Status: &v1.ImageRegistryStatus{Phase: registryPhase},
	}}, nil).Maybe()
}

// wantedJob is the job the controller creates for accessLogDataset.
func wantedJob(t *testing.T) *v1.Job {
	t.Helper()

	c, store := newBuildController(t)
	expectSource(store, v1.ImageRegistryPhaseCONNECTED)

	job, _, problem, err := c.buildJob(accessLogDataset("", 0))
	require.NoError(t, err)
	require.Empty(t, problem)

	job.ID = 42

	return job
}

func expectSoftDelete(store *storagemocks.MockStorage) {
	store.On("UpdateJob", "42", mock.MatchedBy(func(j *v1.Job) bool {
		return j.Metadata != nil && j.Metadata.DeletionTimestamp != "" && j.Metadata.Name == "dataset-5" && j.Spec == nil && j.Status == nil
	})).Return(nil).Once()
}

func TestDatasetBuildJobSpec(t *testing.T) {
	job := wantedJob(t)

	assert.Equal(t, "dataset-5", job.Metadata.Name)
	assert.Equal(t, "ws", job.Metadata.Workspace)
	assert.Equal(t, map[string]string{"neutree.ai/owner-kind": "Dataset"}, job.Metadata.Labels)

	spec, err := json.Marshal(job.Spec)
	require.NoError(t, err)
	assert.JSONEq(t, `{"cluster":"k8s","image":"registry.example.com/team/neutree/llm-bench:`+component.LLMBench+`",
		"command":["llm-bench","dataset","extract"],"timeout_seconds":1800,"resources":{"cpu":"1","memory":"2"},
		"env":{"CONTROL_PLANE_DATASET_SOURCE_URL":"https://cp.example.com/api/v1/datasets/ws/peak/source","DATASET_MAX_REQUESTS":"200"}}`, string(spec))
}

func TestDatasetBuildStart(t *testing.T) {
	jobQuery := byWorkspaceName("ws", "dataset-5")

	t.Run("creates the job", func(t *testing.T) {
		c, store := newBuildController(t)
		expectSource(store, v1.ImageRegistryPhaseCONNECTED)
		store.On("ListJob", jobQuery).Return(nil, nil).Once()
		store.On("CreateJob", mock.Anything).Return(nil).Once()
		store.On("ListJob", jobQuery).Return([]v1.Job{*wantedJob(t)}, nil).Once()

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(accessLogDataset("", 0)))
		assert.Equal(t, v1.DatasetPhaseBUILDING, status.Phase)
		assert.Equal(t, 42, status.JobID)
	})

	t.Run("fails when the image is missing", func(t *testing.T) {
		c, store := newBuildController(t)
		c.imageService = imageServiceAnswering(t, false, nil)
		expectSource(store, v1.ImageRegistryPhaseCONNECTED)
		store.On("ListJob", jobQuery).Return(nil, nil).Once()

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(accessLogDataset("", 0)))
		assert.Equal(t, v1.DatasetPhaseFAILED, status.Phase)
		assert.Equal(t, v1.DatasetReasonImageNotFound, status.Reason)
		assert.Equal(t, missingImageMessage("registry.example.com/team"), status.ErrorMessage)
		assert.Zero(t, status.JobID)
		store.AssertNotCalled(t, "CreateJob", mock.Anything)
	})

	t.Run("creates the job when the image check fails", func(t *testing.T) {
		c, store := newBuildController(t)
		c.imageService = imageServiceAnswering(t, false, errors.New("401"))
		expectSource(store, v1.ImageRegistryPhaseCONNECTED)
		store.On("ListJob", jobQuery).Return(nil, nil).Once()
		store.On("CreateJob", mock.Anything).Return(nil).Once()
		store.On("ListJob", jobQuery).Return([]v1.Job{*wantedJob(t)}, nil).Once()

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(accessLogDataset("", 0)))
		assert.Equal(t, v1.DatasetPhaseBUILDING, status.Phase)
		assert.Empty(t, status.ErrorMessage)
	})

	t.Run("adopts the job of an interrupted start", func(t *testing.T) {
		c, store := newBuildController(t)
		c.imageService = imageServiceAnswering(t, false, nil)
		expectSource(store, v1.ImageRegistryPhaseCONNECTED)
		store.On("ListJob", jobQuery).Return([]v1.Job{*wantedJob(t)}, nil).Once()

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(accessLogDataset(v1.DatasetPhasePENDING, 0)))
		assert.Equal(t, 42, status.JobID)
	})

	for name, change := range map[string]func(spec *v1.JobSpec){
		"image":     func(s *v1.JobSpec) { s.Image = "evil/image" },
		"command":   func(s *v1.JobSpec) { s.Command = []string{"sh"} },
		"extra env": func(s *v1.JobSpec) { s.Env["LD_PRELOAD"] = "x" },
		"cluster":   func(s *v1.JobSpec) { s.Cluster = "other" },
		"timeout":   func(s *v1.JobSpec) { *s.TimeoutSeconds = 1 },
		"cancel":    func(s *v1.JobSpec) { s.Cancel = true },
	} {
		t.Run("never records a job of a user, different "+name, func(t *testing.T) {
			c, store := newBuildController(t)
			expectSource(store, v1.ImageRegistryPhaseCONNECTED)

			job := wantedJob(t)
			change(job.Spec)
			store.On("ListJob", jobQuery).Return([]v1.Job{*job}, nil).Once()

			status := expectDatasetStatus(store)
			require.NoError(t, c.Reconcile(accessLogDataset("", 0)))
			assert.Equal(t, v1.DatasetPhaseFAILED, status.Phase)
			assert.Equal(t, v1.DatasetReasonJobFailed, status.Reason)
			assert.Zero(t, status.JobID)
		})
	}

	t.Run("waits for a job that is being deleted", func(t *testing.T) {
		c, store := newBuildController(t)
		expectSource(store, v1.ImageRegistryPhaseCONNECTED)

		job := wantedJob(t)
		job.Metadata.DeletionTimestamp = "2026-12-20T00:00:00Z"
		store.On("ListJob", jobQuery).Return([]v1.Job{*job}, nil).Once()

		status := expectDatasetStatus(store)
		require.Error(t, c.Reconcile(accessLogDataset("", 0)))
		assert.Equal(t, v1.DatasetPhasePENDING, status.Phase)
		assert.Zero(t, status.JobID)
	})

	t.Run("registry not connected is retried", func(t *testing.T) {
		c, store := newBuildController(t)
		expectSource(store, v1.ImageRegistryPhaseFAILED)

		status := expectDatasetStatus(store)
		require.Error(t, c.Reconcile(accessLogDataset("", 0)))
		assert.Equal(t, v1.DatasetPhasePENDING, status.Phase)
		assert.Contains(t, status.ErrorMessage, "not connected")
	})

	t.Run("missing endpoint", func(t *testing.T) {
		c, store := newBuildController(t)
		store.On("ListEndpoint", mock.Anything).Return(nil, nil)

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(accessLogDataset("", 0)))
		assert.Equal(t, v1.DatasetReasonInvalidSource, status.Reason)
	})

	t.Run("no external URL", func(t *testing.T) {
		c, store := newBuildController(t)
		c.apiExternalURL = ""

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(accessLogDataset("", 0)))
		assert.Equal(t, v1.DatasetPhaseFAILED, status.Phase)
		assert.Equal(t, v1.DatasetReasonNotConfigured, status.Reason)
	})
}

func TestDatasetBuildFailures(t *testing.T) {
	code := func(n int) *int { return &n }

	for _, tt := range []struct {
		name   string
		status *v1.JobStatus
		getErr error
		want   string
	}{
		{"no matching requests", &v1.JobStatus{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode, ExitCode: code(3)}, nil, v1.DatasetReasonNoMatchingRequests},
		{"too large", &v1.JobStatus{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode, ExitCode: code(4)}, nil, v1.DatasetReasonContentTooLarge},
		{"no trace store", &v1.JobStatus{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode, ExitCode: code(5)}, nil, v1.DatasetReasonNotConfigured},
		{"other exit code", &v1.JobStatus{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode, ExitCode: code(1)}, nil, v1.DatasetReasonJobFailed},
		{"timeout", &v1.JobStatus{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonTimeout}, nil, v1.DatasetReasonJobFailed},
		{"job cancelled by a user", &v1.JobStatus{Phase: v1.JobPhaseCANCELLED}, nil, v1.DatasetReasonJobFailed},
		{"job row gone", nil, storage.ErrResourceNotFound, v1.DatasetReasonJobFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, store := newBuildController(t)

			if tt.getErr != nil {
				store.On("GetJob", "42").Return(nil, tt.getErr)
			} else {
				tt.status.ErrorMessage = "why"
				store.On("GetJob", "42").Return(&v1.Job{ID: 42, Status: tt.status}, nil)
			}

			status := expectDatasetStatus(store)
			require.NoError(t, c.Reconcile(accessLogDataset(v1.DatasetPhaseBUILDING, 42)))
			assert.Equal(t, v1.DatasetPhaseFAILED, status.Phase)
			assert.Equal(t, tt.want, status.Reason)
			assert.NotEmpty(t, status.ErrorMessage)
			assert.Equal(t, 42, status.JobID, "the failed job is kept for its logs")
		})
	}

	t.Run("database error keeps Building", func(t *testing.T) {
		c, store := newBuildController(t)
		store.On("GetJob", "42").Return(nil, errors.New("down"))

		status := expectDatasetStatus(store)
		require.Error(t, c.Reconcile(accessLogDataset(v1.DatasetPhaseBUILDING, 42)))
		assert.Equal(t, v1.DatasetPhaseBUILDING, status.Phase)
		assert.Equal(t, 42, status.JobID)
	})

	t.Run("a pending job passes its message on", func(t *testing.T) {
		c, store := newBuildController(t)
		store.On("GetJob", "42").Return(&v1.Job{Status: &v1.JobStatus{Phase: v1.JobPhasePENDING, ErrorMessage: "image pull failed"}}, nil)

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(accessLogDataset(v1.DatasetPhaseBUILDING, 42)))
		assert.Equal(t, v1.DatasetPhaseBUILDING, status.Phase)
		assert.Equal(t, "image pull failed", status.ErrorMessage)
	})
}

func TestDatasetBuildFinish(t *testing.T) {
	finish := func(t *testing.T, result string) (*v1.DatasetStatus, *storagemocks.MockStorage) {
		t.Helper()

		c, store := newBuildController(t)
		store.On("GetJob", "42").Return(&v1.Job{Status: &v1.JobStatus{Phase: v1.JobPhaseSUCCEEDED}}, nil)
		store.On("CallDatabaseFunction", "finish_dataset", map[string]interface{}{"p_dataset_id": 5, "p_job_id": 42}, mock.Anything).
			Run(func(args mock.Arguments) { require.NoError(t, json.Unmarshal([]byte(result), args.Get(2))) }).Return(nil).Once()

		status := &v1.DatasetStatus{}
		store.On("UpdateDataset", "5", mock.Anything).Run(func(args mock.Arguments) {
			*status = *args.Get(1).(*v1.Dataset).Status //nolint:errcheck
		}).Return(nil).Maybe()

		require.NoError(t, c.Reconcile(accessLogDataset(v1.DatasetPhaseBUILDING, 42)))

		return status, store
	}

	info := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	status, _ := finish(t, `{"result":"ok","content_sha256":"abc","content_size":9,"info":"`+info(`{"requests":3,"truncated":true}`)+`"}`)
	assert.Equal(t, v1.DatasetPhaseREADY, status.Phase)
	assert.Equal(t, "abc", status.ContentSHA256)
	assert.Equal(t, int64(9), status.ContentSize)
	assert.Equal(t, 3, status.Summary.Requests)
	assert.True(t, *status.Summary.Truncated)
	assert.Equal(t, 42, status.JobID, "kept until the job is deleted")

	for name, result := range map[string]string{
		"missing upload": `{"result":"missing"}`,
		"not JSON":       `{"result":"ok","info":"` + info("oops") + `"}`,
		"no requests":    `{"result":"ok","info":"` + info("{}") + `"}`,
	} {
		status, _ := finish(t, result)
		assert.Equal(t, v1.DatasetReasonJobFailed, status.Reason, name)
	}

	_, store := finish(t, `{"result":"conflict"}`)
	store.AssertNotCalled(t, "UpdateDataset", mock.Anything, mock.Anything)
}

func TestDatasetReleasesItsJob(t *testing.T) {
	t.Run("ready", func(t *testing.T) {
		c, store := newBuildController(t)
		store.On("GetJob", "42").Return(wantedJob(t), nil)
		expectSoftDelete(store)

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(accessLogDataset(v1.DatasetPhaseREADY, 42)))
		assert.Equal(t, v1.DatasetPhaseREADY, status.Phase)
		assert.Zero(t, status.JobID)
	})

	t.Run("failed keeps it", func(t *testing.T) {
		c, _ := newBuildController(t)
		require.NoError(t, c.Reconcile(accessLogDataset(v1.DatasetPhaseFAILED, 42)))
	})

	t.Run("cancel after the end changes nothing", func(t *testing.T) {
		for _, phase := range []v1.DatasetPhase{v1.DatasetPhaseREADY, v1.DatasetPhaseFAILED, v1.DatasetPhaseCANCELLED} {
			c, _ := newBuildController(t)
			ds := accessLogDataset(phase, 0)
			ds.Spec.Cancel = true
			require.NoError(t, c.Reconcile(ds))
		}
	})

	stops := map[string]func(ds *v1.Dataset) v1.DatasetPhase{
		"cancelled": func(ds *v1.Dataset) v1.DatasetPhase { ds.Spec.Cancel = true; return v1.DatasetPhaseCANCELLED },
		"deleted": func(ds *v1.Dataset) v1.DatasetPhase {
			ds.Metadata.DeletionTimestamp = "2026-12-21T00:00:00Z"
			return v1.DatasetPhaseDELETED
		},
	}

	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			c, store := newBuildController(t)
			store.On("GetJob", "42").Return(wantedJob(t), nil)
			expectSoftDelete(store)

			ds := accessLogDataset(v1.DatasetPhaseBUILDING, 42)
			want := stop(ds)
			status := expectDatasetStatus(store)
			require.NoError(t, c.Reconcile(ds))
			assert.Equal(t, want, status.Phase)
		})

		t.Run(name+" before job_id was recorded", func(t *testing.T) {
			c, store := newBuildController(t)
			store.On("ListJob", byWorkspaceName("ws", "dataset-5")).Return([]v1.Job{*wantedJob(t)}, nil)
			expectSoftDelete(store)

			ds := accessLogDataset(v1.DatasetPhasePENDING, 0)
			want := stop(ds)
			status := expectDatasetStatus(store)
			require.NoError(t, c.Reconcile(ds))
			assert.Equal(t, want, status.Phase)
		})

		t.Run(name+" leaves the job of a user alone", func(t *testing.T) {
			c, store := newBuildController(t)
			job := wantedJob(t)
			job.Spec.Env = nil
			store.On("ListJob", byWorkspaceName("ws", "dataset-5")).Return([]v1.Job{*job}, nil)

			ds := accessLogDataset(v1.DatasetPhasePENDING, 0)
			stop(ds)
			expectDatasetStatus(store)
			require.NoError(t, c.Reconcile(ds))
		})

		t.Run(name+" is retried when the job cannot be deleted", func(t *testing.T) {
			c, store := newBuildController(t)
			store.On("GetJob", "42").Return(wantedJob(t), nil)
			store.On("UpdateJob", "42", mock.Anything).Return(errors.New("down"))

			ds := accessLogDataset(v1.DatasetPhaseBUILDING, 42)
			stop(ds)
			require.Error(t, c.Reconcile(ds))
		})
	}
}

func TestDatasetBuildCluster(t *testing.T) {
	inWorkspace := storage.ListOption{Filters: []storage.Filter{{Column: "metadata->workspace", Operator: "eq", Value: `"ws"`}}}
	jobQuery := byWorkspaceName("ws", "dataset-5")

	cluster := func(id int, name string, phase v1.ClusterPhase, registry string) v1.Cluster {
		return v1.Cluster{ID: id, Metadata: &v1.Metadata{Name: name, Workspace: "ws"},
			Spec: &v1.ClusterSpec{ImageRegistry: registry}, Status: &v1.ClusterStatus{Phase: phase}}
	}
	registry := func(name string, phase v1.ImageRegistryPhase) v1.ImageRegistry {
		return v1.ImageRegistry{Metadata: &v1.Metadata{Name: name, Workspace: "ws"},
			Spec:   &v1.ImageRegistrySpec{URL: "https://registry.example.com", Repository: "team"},
			Status: &v1.ImageRegistryStatus{Phase: phase}}
	}
	deleting := cluster(1, "deleting", v1.ClusterPhaseRunning, "good")
	deleting.Metadata.DeletionTimestamp = "2026-12-20T00:00:00Z"
	clusters := []v1.Cluster{
		cluster(9, "later", v1.ClusterPhaseRunning, "good"),
		deleting,
		cluster(2, "down", v1.ClusterPhaseFailed, "good"),
		cluster(3, "no-registry", v1.ClusterPhaseRunning, "bad"),
		cluster(5, "first", v1.ClusterPhaseRunning, "good"),
	}
	registries := []v1.ImageRegistry{registry("good", v1.ImageRegistryPhaseCONNECTED), registry("bad", v1.ImageRegistryPhaseFAILED)}

	expectWorkspace := func(store *storagemocks.MockStorage, clusters []v1.Cluster) {
		store.On("ListCluster", inWorkspace).Return(append([]v1.Cluster(nil), clusters...), nil).Maybe()
		store.On("ListImageRegistry", inWorkspace).Return(registries, nil).Maybe()

		for _, cl := range clusters {
			store.On("ListCluster", byWorkspaceName("ws", cl.Metadata.Name)).Return([]v1.Cluster{cl}, nil).Maybe()
		}

		for _, r := range registries {
			store.On("ListImageRegistry", byWorkspaceName("ws", r.Metadata.Name)).Return([]v1.ImageRegistry{r}, nil).Maybe()
		}
	}

	for name, source := range map[string]v1.DatasetAccessLog{
		"no filter":         {},
		"an API key":        {APIKeyID: "6f1c2d3e-0000-4000-8000-000000000001", Model: "qwen3"},
		"own endpoints":     {EndpointType: v1.DatasetEndpointTypeEndpoint},
		"external endpoint": {EndpointType: v1.DatasetEndpointTypeExternalEndpoint, Endpoint: "gpt"},
	} {
		t.Run("picks the first usable cluster, "+name, func(t *testing.T) {
			c, store := newBuildController(t)
			expectWorkspace(store, clusters)
			store.On("ListJob", jobQuery).Return(nil, nil)

			ds := accessLogDataset("", 0)
			source.StartTime, source.EndTime, source.MaxRequests = ds.Spec.AccessLog.StartTime, ds.Spec.AccessLog.EndTime, ds.Spec.AccessLog.MaxRequests
			ds.Spec.AccessLog = &source

			job, _, problem, err := c.buildJob(ds)
			require.NoError(t, err)
			require.Empty(t, problem)
			assert.Equal(t, "first", job.Spec.Cluster)
			store.AssertNotCalled(t, "ListEndpoint", mock.Anything)
		})
	}

	external := func() *v1.Dataset {
		ds := accessLogDataset("", 0)
		ds.Spec.AccessLog.EndpointType = v1.DatasetEndpointTypeExternalEndpoint

		return ds
	}

	t.Run("keeps the cluster of a job created before", func(t *testing.T) {
		c, store := newBuildController(t)
		expectWorkspace(store, clusters)

		// Created on "later" while "first" was down.
		store.On("ListJob", jobQuery).Return(nil, nil).Once()
		job, _, _, err := c.buildJob(external())
		require.NoError(t, err)
		job.ID, job.Spec.Cluster = 42, "later"
		store.On("ListJob", jobQuery).Return([]v1.Job{*job}, nil)

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(external()))
		assert.Equal(t, v1.DatasetPhaseBUILDING, status.Phase)
		assert.Equal(t, 42, status.JobID)
	})

	t.Run("no cluster", func(t *testing.T) {
		c, store := newBuildController(t)
		expectWorkspace(store, nil)
		store.On("ListJob", jobQuery).Return(nil, nil)

		status := expectDatasetStatus(store)
		require.NoError(t, c.Reconcile(external()))
		assert.Equal(t, v1.DatasetPhaseFAILED, status.Phase)
		assert.Equal(t, v1.DatasetReasonInvalidSource, status.Reason)
		assert.Contains(t, status.ErrorMessage, "no cluster")
	})

	t.Run("no usable cluster is retried", func(t *testing.T) {
		c, store := newBuildController(t)
		expectWorkspace(store, clusters[1:4])
		store.On("ListJob", jobQuery).Return(nil, nil)

		status := expectDatasetStatus(store)
		require.Error(t, c.Reconcile(external()))
		assert.Equal(t, v1.DatasetPhasePENDING, status.Phase)
		assert.Contains(t, status.ErrorMessage, "Running with a connected image registry")
	})
}
