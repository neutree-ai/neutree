package models

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lease/leasetest"
	"github.com/neutree-ai/neutree/internal/lifecycle"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

// leaseObjects lists the Lease objects in the fake cluster.
func leaseObjects(t *testing.T, cs *fake.Clientset) []string {
	t.Helper()

	list, err := cs.CoordinationV1().Leases("ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)

	names := make([]string, 0, len(list.Items))
	for _, l := range list.Items {
		names = append(names, l.Annotations["neutree.ai/lease-key"])
	}

	return names
}

// assertFreeNow checks that another replica takes every lock of the session at
// once, without waiting for a TTL.
func assertFreeNow(t *testing.T, leases *lease.Client, id string, files int) {
	t.Helper()

	keys := []string{uploadLeasePrefix + id}
	for i := range files {
		keys = append(keys, uploadLeasePrefix+tusUploadID(id, i))
	}

	for _, key := range keys {
		state, err := leases.Acquire(context.Background(), key, "replica-b/x", time.Minute)
		require.NoError(t, err)
		assert.True(t, state.Acquired, "%s is free at once", key)
	}
}

// On Kubernetes every lock is a Lease object; uploading, reading, completing
// and deleting a session leave none behind, so no other replica waits a TTL.
func TestUpload_LeaseObjectsAreDeleted(t *testing.T) {
	t.Run("upload, status reads and delete", func(t *testing.T) {
		cs := leasetest.NewCASClientset()
		leases := lease.NewClient(lease.NewKubernetes(cs, "ns"))
		store := newUploadStore(t, v1.BentoMLModelRegistryType)
		srv, _ := store.serve(t, leases)

		f := newFixture()
		id := createSession(t, srv, f.createBody("m", "v1", false))
		uploadWhole(t, srv, id, f, "model.safetensors")
		assert.Empty(t, leaseObjects(t, cs), "a PATCH deletes its file's lease when it ends")

		resp, _ := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
		require.Equal(t, http.StatusOK, resp.StatusCode)

		req, err := http.NewRequest(http.MethodDelete, srv.URL+uploadsPath+"/"+id, nil)
		require.NoError(t, err)
		resp, err = http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusNoContent, resp.StatusCode)

		assert.Empty(t, leaseObjects(t, cs), "delete deletes the session's and files' leases")
		assertFreeNow(t, leases, id, len(f.paths))
	})

	t.Run("publish", func(t *testing.T) {
		cs := leasetest.NewCASClientset()
		leases := lease.NewClient(lease.NewKubernetes(cs, "ns"))
		store := newUploadStore(t, v1.BentoMLModelRegistryType)
		srv, _ := store.serve(t, leases)

		f := newFixture()
		id := createSession(t, srv, f.createBody("m", "v1", false))

		uploadWhole(t, srv, id, f, "")

		out := completeUpload(t, srv, id, "")
		require.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)

		// The background run releases after it records the result.
		require.Eventually(t, func() bool { return len(leaseObjects(t, cs)) == 0 },
			5*time.Second, 10*time.Millisecond, "left: %v", leaseObjects(t, cs))
	})

	t.Run("shutdown", func(t *testing.T) {
		cs := leasetest.NewCASClientset()
		leases := lease.NewClient(lease.NewKubernetes(cs, "ns"))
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

		patch := startPatch(t, srv.URL+location, len(data), data[:1<<20+100])

		require.Eventually(t, func() bool { return fileStarted(srv, location) }, 5*time.Second, 20*time.Millisecond)
		require.NotEmpty(t, leaseObjects(t, cs), "the PATCH holds its file's lease")

		stopper.Stop()

		assert.Equal(t, http.StatusServiceUnavailable, patch.wait(t), "tusd answers ERR_SERVER_SHUTDOWN")

		require.Eventually(t, func() bool { return len(leaseObjects(t, cs)) == 0 },
			time.Second, 10*time.Millisecond, "the interrupted PATCH deletes its lease")
		assertFreeNow(t, leases, id, len(f.paths))
	})
}
