package models

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lease/leasetest"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

// leaseCalls records the Lease API calls a fake clientset serves.
type leaseCalls struct {
	mu    sync.Mutex
	calls []leaseCall
}

type leaseCall struct {
	verb, name string
}

func countLeaseCalls(cs *fake.Clientset) *leaseCalls {
	c := &leaseCalls{}

	cs.PrependReactor("*", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
		call := leaseCall{verb: action.GetVerb()}

		switch a := action.(type) {
		case k8stesting.CreateAction:
			if l, ok := a.GetObject().(*coordinationv1.Lease); ok {
				call.name = l.Name
			}
		case k8stesting.UpdateAction:
			if l, ok := a.GetObject().(*coordinationv1.Lease); ok {
				call.name = l.Name
			}
		case k8stesting.GetAction:
			call.name = a.GetName()
		case k8stesting.DeleteAction:
			call.name = a.GetName()
		}

		c.mu.Lock()
		c.calls = append(c.calls, call)
		c.mu.Unlock()

		return false, nil, nil
	})

	return c
}

// take returns the calls recorded so far and starts over.
func (c *leaseCalls) take() []leaseCall {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := c.calls
	c.calls = nil

	return out
}

// manyFilesFixture is newFixture with n more small files.
func manyFilesFixture(n int) uploadFixture {
	f := newFixture()

	for i := range n {
		p := fmt.Sprintf("extra/part-%04d.txt", i)
		f.paths = append(f.paths, p)
		f.data[p] = []byte(p)
	}

	return f
}

// writeAll puts every file of the session in place directly, which is quicker
// than a POST and a PATCH per file.
func writeAll(t *testing.T, store *uploadStore, id string, f uploadFixture) {
	t.Helper()

	session := openTestSession(t, store, id)

	for i, p := range f.paths {
		require.NoError(t, session.CreateFile(i))
		_, err := session.WriteAt(i, 0, bytes.NewReader(f.data[p]))
		require.NoError(t, err)
	}
}

// A complete and a delete of a session with hundreds of files touch no file's
// Lease object one by one: on Kubernetes those calls share one rate-limited
// client, and holding a lease per file lost the session's lease past about 75
// files. The drain is a List per poll.
func TestUpload_ManyFilesTakeNoFileLease(t *testing.T) {
	const files = 400

	cs := leasetest.NewCASClientset()
	calls := countLeaseCalls(cs)
	leases := lease.NewClient(lease.NewKubernetes(cs, "ns"))
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, _ := store.serve(t, leases)

	f := manyFilesFixture(files)

	fileLeases := func(id string) map[string]bool {
		out := map[string]bool{}
		for i := range f.paths {
			out[lease.ObjectName(uploadLeasePrefix+tusUploadID(id, i))] = true
		}

		return out
	}

	check := func(what string, got []leaseCall, fileObjects map[string]bool) {
		t.Helper()

		lists := 0

		for _, c := range got {
			assert.False(t, fileObjects[c.name], "%s: %s of a file's lease", what, c.verb)

			if c.verb == "list" {
				lists++
			}
		}

		assert.GreaterOrEqual(t, lists, 1, "%s drains with a List", what)
		assert.Less(t, len(got), 40, "%s: %d Lease calls for %d files", what, len(got), files+3)
		t.Logf("%s: %d Lease calls (%d List) for %d files", what, len(got), lists, files+3)
	}

	id := createSession(t, srv, f.createBody("m", "v1", false))
	writeAll(t, store, id, f)
	calls.take()

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode, out)
	check("complete request", calls.take(), fileLeases(id))

	out = waitComplete(t, srv, id)
	require.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)

	run := calls.take()
	for _, c := range run {
		assert.False(t, fileLeases(id)[c.name], "complete run: %s of a file's lease", c.verb)
	}

	t.Logf("complete run: %d Lease calls", len(run))

	id = createSession(t, srv, f.createBody("m", "v2", false))
	writeAll(t, store, id, f)
	calls.take()

	resp, out = doJSON(t, http.MethodDelete, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode, out)
	check("delete", calls.take(), fileLeases(id))
}

// A file's lock taken before the complete recorded itself, by a write that
// passed the phase check, is waited for: the complete answers only once it is
// free, and asks its holder to let go meanwhile.
func TestUpload_CompleteWaitsForFileLockTakenBefore(t *testing.T) {
	leases := lease.NewClient(lease.NewInMemory())
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, _ := store.serve(t, leases)

	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	file, err := leases.Hold(context.Background(), uploadLeasePrefix+tusUploadID(id, 2), "patch-host/1/f", testLeaseOptions)
	require.NoError(t, err)

	answered := make(chan int, 1)

	go func() {
		resp, _ := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
		answered <- resp.StatusCode
	}()

	select {
	case <-file.ReleaseRequested():
	case <-time.After(5 * time.Second):
		t.Fatal("the complete did not ask the file's holder to let go")
	}

	session := openTestSession(t, store, id)
	rec, err := session.Completion()
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, bentoml.UploadPhaseCompleting, rec.Phase, "recorded before the wait")

	select {
	case code := <-answered:
		t.Fatalf("answered %d while a file's lock was held", code)
	case <-time.After(3 * testLeaseOptions.PollInterval):
	}

	require.NoError(t, file.Release())

	select {
	case code := <-answered:
		require.Equal(t, http.StatusAccepted, code)
	case <-time.After(5 * time.Second):
		t.Fatal("the complete did not go on once the file's lock was free")
	}

	out := waitComplete(t, srv, id)
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
}

// A file's lock that is not let go within the wait refuses the complete as
// busy and takes the record back, as a refused complete leaves none.
func TestUpload_CompleteRefusedWhileFileLockHeld(t *testing.T) {
	leases := lease.NewClient(lease.NewInMemory())
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, _ := store.serve(t, leases)

	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	file, err := leases.Hold(context.Background(), uploadLeasePrefix+tusUploadID(id, 0), "stuck-host/1/f", testLeaseOptions)
	require.NoError(t, err)

	defer file.Release() //nolint:errcheck

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
	require.Equal(t, http.StatusConflict, resp.StatusCode, out)
	assert.Equal(t, reasonUploadBusy, out["reason"])
	assert.Contains(t, out["message"], "file "+f.paths[0])

	resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseUploading), out["phase"])
	assert.Nil(t, out["error"])
	assertFree(t, leases, id)

	require.NoError(t, file.Release())

	out = completeUpload(t, srv, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
}

// A complete that loses the session's lease before it starts running does not
// answer 202 and leaves the record to whoever holds the lease next; it reads
// as interrupted and the session can be completed again.
func TestUpload_CompleteLostBeforeRunning(t *testing.T) {
	backend := newKillableBackend()
	leases := lease.NewClient(backend)
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, u := store.serve(t, leases)

	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")

	// Keeps the complete in its drain.
	file, err := leases.Hold(context.Background(), uploadLeasePrefix+tusUploadID(id, 0), "stuck-host/1/f", testLeaseOptions)
	require.NoError(t, err)

	answered := make(chan map[string]any, 1)

	go func() {
		resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
		out["status"] = resp.StatusCode
		answered <- out
	}()

	select {
	case <-file.ReleaseRequested():
	case <-time.After(5 * time.Second):
		t.Fatal("the complete did not reach its drain")
	}

	backend.kill(u.owner)

	var out map[string]any

	select {
	case out = <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the complete did not stop when its lease was lost")
	}

	assert.Equal(t, http.StatusConflict, out["status"], out)
	assert.Equal(t, reasonCompleteInterrupted, out["reason"])

	rec, err := openTestSession(t, store, id).Completion()
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, bentoml.UploadPhaseCompleting, rec.Phase, "not taken back by a server that lost the lease")

	resp, out := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseFailed), out["phase"])

	failure, _ := out["error"].(map[string]any)
	assert.Equal(t, reasonCompleteInterrupted, failure["reason"])

	require.NoError(t, file.Release())

	srv2, _ := store.serve(t, leases)
	out = completeUpload(t, srv2, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
}
