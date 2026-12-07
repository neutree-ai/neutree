package models

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

// writeCompletion puts a completion record in place, as another process would.
func writeCompletion(t *testing.T, home, id string, rec bentoml.UploadCompletion) {
	t.Helper()

	data, err := json.Marshal(rec)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".staging", "upload-"+id, "completion.json"), data, 0o644))
}

func TestUpload_CompleteFailureIsReported(t *testing.T) {
	srv, _ := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()
	f.data["config.json"] = []byte(`{not json`)

	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	out := completeUpload(t, srv, id, "")
	require.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"], out)

	failure, _ := out["error"].(map[string]any)
	assert.Equal(t, reasonCheckFailed, failure["reason"])
	assert.NotEmpty(t, failure["problems"])
	assert.NotEmpty(t, failure["message"])

	completion, _ := out["completion"].(map[string]any)
	assert.Equal(t, string(bentoml.CompleteStepChecking), completion["step"], "the step it failed at")
	assert.NotEmpty(t, completion["finished_at"])

	// A failed session can be completed again.
	out = completeUpload(t, srv, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"])
}

// What can be checked at once is answered at once.
func TestUpload_CompleteRefusesUpFront(t *testing.T) {
	srv, _ := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()

	first := createSession(t, srv, f.createBody("m", "v1", false))
	second := createSession(t, srv, f.createBody("m", "v1", false))

	uploadWhole(t, srv, first, f, "")
	uploadWhole(t, srv, second, f, "")

	out := completeUpload(t, srv, first, "")
	require.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+second+"/complete", "")
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, reasonAlreadyExists, out["reason"])

	resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+second, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseUploading), out["phase"], "a refused complete leaves no record")
}

// A complete run by another replica is waited for while its record is fresh,
// and reported as interrupted once it is not.
func TestUpload_CompleteOnAnotherReplica(t *testing.T) {
	srv, store := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	now := time.Now().UTC()
	writeCompletion(t, store.home, id, bentoml.UploadCompletion{
		Phase: bentoml.UploadPhaseCompleting, Step: bentoml.CompleteStepHashing,
		Owner: "another-host/1", StartedAt: now, UpdatedAt: now,
	})

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
	assert.Equal(t, http.StatusAccepted, resp.StatusCode, "asking again while it runs is not an error")
	assert.Equal(t, string(bentoml.UploadPhaseCompleting), out["phase"])

	resp, out = doJSON(t, http.MethodDelete, srv.URL+uploadsPath+"/"+id, "")
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, reasonUploadBusy, out["reason"])

	patch := tusPatch(t, srv.URL+uploadsPath+"/"+id+"/files/0", 0, f.data["config.json"])
	assert.Equal(t, http.StatusConflict, patch.StatusCode, "no writes while it runs")

	stale := now.Add(-2 * bentoml.CompleteStaleAfter)
	writeCompletion(t, store.home, id, bentoml.UploadCompletion{
		Phase: bentoml.UploadPhaseCompleting, Step: bentoml.CompleteStepHashing,
		Owner: "another-host/1", StartedAt: stale, UpdatedAt: stale,
	})

	resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"])

	failure, _ := out["error"].(map[string]any)
	assert.Equal(t, reasonCompleteInterrupted, failure["reason"])

	out = completeUpload(t, srv, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
}

// A record left by an earlier run of this server is not waited out: that
// process is gone, whatever the record's age.
func TestUpload_CompleteAfterRestart(t *testing.T) {
	host, err := os.Hostname()
	require.NoError(t, err)

	srv, store := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	now := time.Now().UTC()
	writeCompletion(t, store.home, id, bentoml.UploadCompletion{
		Phase: bentoml.UploadPhaseCompleting, Step: bentoml.CompleteStepHashing,
		Owner: host + "/earlier", StartedAt: now, UpdatedAt: now,
	})

	resp, out := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"])

	out = completeUpload(t, srv, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)

	// Died right after the rename: the tree is gone, so it did publish.
	writeCompletion(t, store.home, id, bentoml.UploadCompletion{
		Phase: bentoml.UploadPhaseCompleting, Step: bentoml.CompleteStepPublishing,
		Owner: host + "/earlier", StartedAt: now, UpdatedAt: now,
	})

	resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"])

	result, _ := out["result"].(map[string]any)
	assert.Equal(t, "m", result["name"])
}
