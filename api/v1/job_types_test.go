package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobPhaseIsTerminal(t *testing.T) {
	assert.True(t, JobPhaseSUCCEEDED.IsTerminal())
	assert.True(t, JobPhaseFAILED.IsTerminal())
	assert.True(t, JobPhaseCANCELLED.IsTerminal())
	assert.False(t, JobPhasePENDING.IsTerminal())
	assert.False(t, JobPhaseRUNNING.IsTerminal())
	assert.False(t, JobPhaseDELETED.IsTerminal())
	assert.False(t, JobPhase("").IsTerminal())
}

func TestJobEnded(t *testing.T) {
	assert.False(t, (&Job{}).Ended())
	assert.False(t, (&Job{Status: &JobStatus{Phase: JobPhaseRUNNING}}).Ended())
	assert.True(t, (&Job{Status: &JobStatus{Phase: JobPhaseFAILED}}).Ended())
	assert.True(t, (&Job{Status: &JobStatus{Phase: JobPhaseDELETED}}).Ended())
	assert.True(t, (&Job{Metadata: &Metadata{DeletionTimestamp: "x"}, Status: &JobStatus{Phase: JobPhaseRUNNING}}).Ended())
}

func TestJobJSONRoundTrip(t *testing.T) {
	raw := `{
		"id": 3,
		"api_version": "v1",
		"kind": "Job",
		"metadata": {"name": "train", "workspace": "default"},
		"spec": {
			"cluster": "c1",
			"image": "python:3.12",
			"command": ["python", "-c", "print(1)"],
			"env": {"A": "b"},
			"resources": {"cpu": "2", "gpu": "1"},
			"timeout_seconds": 60,
			"cancel": true
		},
		"status": {"phase": "Failed", "reason": "ExitCode", "exit_code": 2, "runtime_ref": "job-1"}
	}`

	var job Job
	require.NoError(t, json.Unmarshal([]byte(raw), &job))

	assert.Equal(t, "train", job.GetName())
	assert.Equal(t, "default", job.GetWorkspace())
	assert.Equal(t, "3", job.GetID())
	assert.Equal(t, []string{"python", "-c", "print(1)"}, job.Spec.Command)
	assert.Equal(t, map[string]string{"A": "b"}, job.Spec.Env)
	assert.Equal(t, 60, *job.Spec.TimeoutSeconds)
	assert.True(t, job.Spec.Cancel)
	assert.Equal(t, JobPhaseFAILED, job.Status.Phase)
	assert.Equal(t, 2, *job.Status.ExitCode)

	out, err := json.Marshal(&job)
	require.NoError(t, err)
	assert.JSONEq(t, raw, string(out))
}

func TestJobAccessorsHandleNilMetadata(t *testing.T) {
	var job Job

	assert.Empty(t, job.GetName())
	assert.Empty(t, job.GetWorkspace())
	assert.Empty(t, job.GetDeletionTimestamp())

	job.SetLabels(map[string]string{"k": "v"})
	assert.Equal(t, map[string]string{"k": "v"}, job.GetLabels())

	job.SetID("9")
	assert.Equal(t, "9", job.GetID())
}

func TestJobListItems(t *testing.T) {
	list := &JobList{}
	list.SetItems(list.GetItems())
	assert.Empty(t, list.Items)

	list.Items = []Job{{Metadata: &Metadata{Name: "a"}}, {Metadata: &Metadata{Name: "b"}}}
	objs := list.GetItems()
	require.Len(t, objs, 2)

	other := &JobList{}
	other.SetItems(objs)
	assert.Equal(t, list.Items, other.Items)
}
