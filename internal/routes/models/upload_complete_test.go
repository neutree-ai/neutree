package models

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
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

// A complete is running while some replica holds the session's lease, and is
// reported as interrupted once nobody does.
func TestUpload_CompleteOnAnotherReplica(t *testing.T) {
	leases := lease.NewClient(lease.NewInMemory())
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, _ := store.serve(t, leases)

	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	other, err := leases.Hold(context.Background(), uploadLeasePrefix+id, "another-host/1/x", testLeaseOptions)
	require.NoError(t, err)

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

	// Gone without recording an end, as when its replica stopped.
	require.NoError(t, other.Release())

	resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"])

	failure, _ := out["error"].(map[string]any)
	assert.Equal(t, reasonCompleteInterrupted, failure["reason"])

	out = completeUpload(t, srv, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
}

// A record that no lease backs, e.g. left by an earlier run of this server, is
// not waited out.
func TestUpload_CompleteAfterRestart(t *testing.T) {
	srv, store := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	now := time.Now().UTC()
	writeCompletion(t, store.home, id, bentoml.UploadCompletion{
		Phase: bentoml.UploadPhaseCompleting, Step: bentoml.CompleteStepHashing,
		Owner: "earlier-host/1", StartedAt: now, UpdatedAt: now,
	})

	resp, out := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"])

	out = completeUpload(t, srv, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)

	// Died right after the rename: the tree is gone, so it did publish.
	writeCompletion(t, store.home, id, bentoml.UploadCompletion{
		Phase: bentoml.UploadPhaseCompleting, Step: bentoml.CompleteStepPublishing,
		Owner: "earlier-host/1", StartedAt: now, UpdatedAt: now,
	})

	resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"])

	result, _ := out["result"].(map[string]any)
	assert.Equal(t, "m", result["name"])
}

// A complete whose replica went away without recording an end is taken over by
// the next complete or delete, which waits for its lease to expire instead of
// answering busy, so one call is enough.
func TestUpload_CompleteAfterCrashInOneCall(t *testing.T) {
	for _, action := range []string{"complete", "delete"} {
		t.Run(action, func(t *testing.T) {
			backend := newKillableBackend()
			backend.takeoverAfter = testLeaseOptions.TTL
			leases := lease.NewClient(backend)
			store := newUploadStore(t, v1.BentoMLModelRegistryType)
			srv, _ := store.serve(t, leases)

			f := newFixture()
			id := createSession(t, srv, f.createBody("m", "v1", false))
			uploadWhole(t, srv, id, f, "")

			_, err := leases.Hold(context.Background(), uploadLeasePrefix+id, "dead-host/1/x", testLeaseOptions)
			require.NoError(t, err)

			now := time.Now().UTC()
			writeCompletion(t, store.home, id, bentoml.UploadCompletion{
				Phase: bentoml.UploadPhaseCompleting, Step: bentoml.CompleteStepHashing,
				Owner: "dead-host/1", StartedAt: now, UpdatedAt: now,
			})
			backend.kill("dead-host/1")

			if action == "delete" {
				resp, out := doJSON(t, http.MethodDelete, srv.URL+uploadsPath+"/"+id, "")
				assert.Equal(t, http.StatusNoContent, resp.StatusCode, out)

				return
			}

			resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
			require.Equal(t, http.StatusAccepted, resp.StatusCode, out)

			out = waitComplete(t, srv, id)
			assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
		})
	}
}

// Two replicas share the leases but not the set of completes each runs. A
// complete on A shows as running on B; once A's session lease is lost, B
// reports it interrupted, A's run stops before publishing, and B completes the
// session in one call, taking over A's lease one TTL after it first sees it.
func TestUpload_CompleteAcrossReplicas(t *testing.T) {
	backend := newKillableBackend()
	backend.takeoverAfter = testLeaseOptions.TTL
	leases := lease.NewClient(backend)
	store := newUploadStore(t, v1.BentoMLModelRegistryType)

	// The complete handler lists endpoints once; the background run's check
	// before publishing is the second call, and is held there.
	var calls atomic.Int32

	entered, proceed := make(chan struct{}), make(chan struct{})
	store.onListEndpoint = func() {
		if calls.Add(1) == 2 {
			close(entered)
			<-proceed
		}
	}

	srvA, uA := store.serve(t, leases)
	srvB, _ := store.serve(t, leases)

	f := newFixture()
	id := createSession(t, srvA, f.createBody("m", "v1", false))
	uploadWhole(t, srvB, id, f, "")

	resp, out := doJSON(t, http.MethodPost, srvA.URL+uploadsPath+"/"+id+"/complete", `{"force":true}`)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, out)

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the complete did not reach its check before publishing")
	}

	resp, out = doJSON(t, http.MethodGet, srvB.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseCompleting), out["phase"])

	// The running complete keeps only the session's lease.
	for i := range f.paths {
		assertFree(t, leases, tusUploadID(id, i))
	}

	resp, out = doJSON(t, http.MethodDelete, srvB.URL+uploadsPath+"/"+id, "")
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, reasonUploadBusy, out["reason"])

	// A stops renewing the session lease.
	backend.kill(uA.owner)

	require.Eventually(t, func() bool {
		resp, out = doJSON(t, http.MethodGet, srvB.URL+uploadsPath+"/"+id, "")

		return resp.StatusCode == http.StatusOK && out["phase"] == string(bentoml.UploadPhaseFailed)
	}, 5*time.Second, 50*time.Millisecond, "B reports the complete interrupted once A's lease expires")

	failure, _ := out["error"].(map[string]any)
	assert.Equal(t, reasonCompleteInterrupted, failure["reason"])

	require.Eventually(t, func() bool { return backend.refused.Load() >= 1 },
		5*time.Second, 10*time.Millisecond, "A notices its lease is lost")
	close(proceed)

	out = waitComplete(t, srvA, id)
	assert.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"])

	failure, _ = out["error"].(map[string]any)
	assert.Equal(t, reasonCompleteInterrupted, failure["reason"], out)
	assert.NoDirExists(t, bentoml.ModelDir(store.home, "m", "v1"), "a lost complete does not publish")

	session, err := bentoml.OpenUploadSession(store.home, id)
	require.NoError(t, err)
	rec, err := session.Completion()
	require.NoError(t, err)
	assert.Equal(t, bentoml.UploadPhaseCompleting, rec.Phase, "a lost complete leaves the record to whoever holds the lease")

	start := time.Now()
	resp, out = doJSON(t, http.MethodPost, srvB.URL+uploadsPath+"/"+id+"/complete", "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, "one call is enough: %v", out)
	assert.Less(t, time.Since(start), 2*testLeaseOptions.TTL, "the dead owner's lease was taken over in one TTL")

	out = waitComplete(t, srvB, id)
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
}

// A PATCH can pass serveTus's check before a complete records that it runs and
// then wait for its file's lock. Once the complete has recorded it and let go
// of the files' locks, keeping only the session's, the PATCH takes the lock and
// is refused without writing.
func TestUpload_PatchWaitingForReleasedFileLockIsRefused(t *testing.T) {
	leases := lease.NewClient(lease.NewInMemory())
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, _ := store.serve(t, leases)

	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))

	data := f.data[f.paths[0]]
	half := len(data) / 2

	resp := tusCreate(t, srv, id, f.paths[0], len(data))
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	location := srv.URL + resp.Header.Get("Location")
	require.Equal(t, http.StatusNoContent, tusPatch(t, location, 0, data[:half]).StatusCode)

	// Stands in for a complete on another replica that holds the session's and
	// the file's locks and has not written its record yet.
	session, err := leases.Hold(context.Background(), uploadLeasePrefix+id, "complete-host/1/s", testLeaseOptions)
	require.NoError(t, err)

	defer session.Release() //nolint:errcheck

	file, err := leases.Hold(context.Background(), uploadLeasePrefix+tusUploadID(id, 0), "complete-host/1/f", testLeaseOptions)
	require.NoError(t, err)

	patched := make(chan *http.Response, 1)

	go func() {
		req, err := http.NewRequest(http.MethodPatch, location, bytes.NewReader(data[half:]))
		if err != nil {
			patched <- nil

			return
		}

		req.Header.Set("Tus-Resumable", "1.0.0")
		req.Header.Set("Upload-Offset", strconv.Itoa(half))
		req.Header.Set("Content-Type", "application/offset+octet-stream")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			patched <- nil

			return
		}

		patched <- resp
	}()

	select {
	case <-file.ReleaseRequested():
	case <-time.After(5 * time.Second):
		t.Fatal("the PATCH did not wait for the file's lock")
	}

	now := time.Now().UTC()
	writeCompletion(t, store.home, id, bentoml.UploadCompletion{
		Phase: bentoml.UploadPhaseCompleting, Step: bentoml.CompleteStepHashing,
		Owner: "complete-host/1", StartedAt: now, UpdatedAt: now,
	})
	require.NoError(t, file.Release())

	var patch *http.Response

	select {
	case patch = <-patched:
	case <-time.After(5 * time.Second):
		t.Fatal("the PATCH did not end once the file's lock was free")
	}

	require.NotNil(t, patch)
	defer patch.Body.Close()

	raw, err := io.ReadAll(patch.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, patch.StatusCode, string(raw))

	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, reasonUploadBusy, body["reason"])

	offset, created, err := openTestSession(t, store, id).FileOffset(0)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, int64(half), offset, "the refused PATCH wrote nothing")

	assertFree(t, leases, tusUploadID(id, 0))
}
