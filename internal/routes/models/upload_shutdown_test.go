package models

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lifecycle"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

// A shutdown interrupts a PATCH, which saves what it wrote and lets go of the
// file's lease, so the client resumes on another replica at once.
func TestUpload_ShutdownInterruptsPatch(t *testing.T) {
	leases := lease.NewClient(lease.NewInMemory())
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, u := store.serve(t, leases)

	stopper := lifecycle.NewStopper()
	u.stopper = stopper

	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	data := f.data["model.safetensors"]

	resp := tusCreate(t, srv, id, "model.safetensors", len(data))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	location := resp.Header.Get("Location")

	pr, pw := io.Pipe()
	defer pw.Close()

	req, err := http.NewRequest(http.MethodPatch, srv.URL+location, pr)
	require.NoError(t, err)
	req.ContentLength = int64(len(data))
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")

	status := make(chan int, 1)

	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			status <- 0

			return
		}

		resp.Body.Close()
		status <- resp.StatusCode
	}()

	sent := 1<<20 + 100
	_, err = pw.Write(data[:sent])
	require.NoError(t, err)

	require.Eventually(t, func() bool { return fileStarted(srv, location) }, 5*time.Second, 20*time.Millisecond)

	stopper.Stop()

	select {
	case code := <-status:
		assert.Equal(t, http.StatusServiceUnavailable, code, "tusd answers ERR_SERVER_SHUTDOWN")
	case <-time.After(testLeaseOptions.TTL):
		t.Fatal("the PATCH did not end on shutdown")
	}

	// tusd unlocks right after it answers.
	require.Eventually(t, func() bool {
		state, err := leases.Acquire(context.Background(), uploadLeasePrefix+tusUploadID(id, 2), "checker/1/x", time.Second)
		if err != nil || !state.Acquired {
			return false
		}

		_, err = leases.Release(context.Background(), uploadLeasePrefix+tusUploadID(id, 2), "checker/1/x")

		return err == nil
	}, time.Second, 10*time.Millisecond, "the PATCH released the file's lease")

	session := openTestSession(t, store, id)
	offset, created, err := session.FileOffset(2)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Positive(t, offset, "what arrived before the shutdown was kept")

	// New uploads are refused until the process exits.
	patch := tusPatch(t, srv.URL+location, int(offset), data[offset:])
	assert.Equal(t, http.StatusServiceUnavailable, patch.StatusCode)

	// Another replica takes over where it stopped.
	srvB, _ := store.serve(t, leases)
	assert.Equal(t, int(offset), tusHead(t, srvB.URL+location))
	patch = tusPatch(t, srvB.URL+location, int(offset), data[offset:])
	assert.Equal(t, http.StatusNoContent, patch.StatusCode)
}

// A shutdown cancels a running complete, which records itself interrupted and
// releases every lease before the stopper's wait returns.
func TestUpload_ShutdownInterruptsComplete(t *testing.T) {
	leases := lease.NewClient(lease.NewInMemory())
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

	srv, u := store.serve(t, leases)

	stopper := lifecycle.NewStopper()
	u.stopper = stopper

	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", `{"force":true}`)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, out)

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the complete did not reach its check before publishing")
	}

	stopper.Stop()

	waitCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, stopper.Wait(waitCtx), context.DeadlineExceeded, "the shutdown waits for the complete")

	close(proceed)

	waitCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, stopper.Wait(waitCtx))

	assertFree(t, leases, id)

	for i := range f.paths {
		assertFree(t, leases, tusUploadID(id, i))
	}

	assert.NoDirExists(t, bentoml.ModelDir(store.home, "m", "v1"), "an interrupted complete does not publish")

	srvB, _ := store.serve(t, leases)
	resp, out = doJSON(t, http.MethodGet, srvB.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"])

	failure, _ := out["error"].(map[string]any)
	assert.Equal(t, reasonCompleteInterrupted, failure["reason"], out)
	assert.Contains(t, failure["message"], errCompleteStopped.Error())

	// Refused here; the client retries on another replica.
	resp, out = doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, out)

	out = completeUpload(t, srvB, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
}
