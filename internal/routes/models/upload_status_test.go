package models

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

// A status read stuck on storage answers storage_slow in time, and polls
// meanwhile join the stuck read instead of starting more.
func TestUpload_StatusAnswersWhileStorageIsStuck(t *testing.T) {
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, u := store.serve(t, lease.NewClient(lease.NewInMemory()))
	u.statusTimeout = 200 * time.Millisecond

	// Mount holds taken and let go, to check none is left behind.
	var held atomic.Int32

	store.ExpectedCalls = nil
	store.On("Connect").Return(nil).Run(func(mock.Arguments) { held.Add(1) })
	store.On("Disconnect").Return(nil).Run(func(mock.Arguments) { held.Add(-1) })

	id := createSession(t, srv, newFixture().createBody("m", "v1", false))

	var reads atomic.Int32

	stuck := make(chan struct{})
	read := u.readStatus
	u.readStatus = func(h *registryHandle, s *bentoml.UploadSession) (*uploadSessionResponse, error) {
		reads.Add(1)
		<-stuck

		return read(h, s)
	}

	for range 3 {
		start := time.Now()
		resp, out := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
		took := time.Since(start)

		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, out)
		assert.Equal(t, reasonStorageSlow, out["reason"])
		assert.Equal(t, "1", resp.Header.Get("Retry-After"))
		assert.Less(t, took, 2*time.Second)
	}

	assert.Equal(t, int32(1), reads.Load(), "polls join the stuck read")

	close(stuck)

	require.Eventually(t, func() bool {
		resp, out := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")

		return resp.StatusCode == http.StatusOK && out["phase"] == string(bentoml.UploadPhaseUploading)
	}, 5*time.Second, 50*time.Millisecond)

	before := reads.Load()
	resp, _ := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, before+1, reads.Load(), "a new read starts once the stuck one ended")

	// The hold the stuck read kept is let go when it ends.
	require.Eventually(t, func() bool { return held.Load() == 0 }, 5*time.Second, 50*time.Millisecond)
}
