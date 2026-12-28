package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lifecycle"
)

// heldPatch is a PATCH whose body is sent bit by bit, so the server keeps
// serving it until the test ends it.
type heldPatch struct {
	pw     *io.PipeWriter
	status chan int
}

func startPatch(t *testing.T, url string, size int, first []byte) *heldPatch {
	t.Helper()

	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })

	req, err := http.NewRequest(http.MethodPatch, url, pr)
	require.NoError(t, err)
	req.ContentLength = int64(size)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")

	p := &heldPatch{pw: pw, status: make(chan int, 1)}

	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			p.status <- 0

			return
		}

		resp.Body.Close()
		p.status <- resp.StatusCode
	}()

	_, err = pw.Write(first)
	require.NoError(t, err)

	return p
}

func (p *heldPatch) wait(t *testing.T) int {
	t.Helper()

	select {
	case code := <-p.status:
		return code
	case <-time.After(10 * time.Second):
		t.Fatal("the PATCH did not end")

		return 0
	}
}

func streamsFixture(files int) uploadFixture {
	f := uploadFixture{data: map[string][]byte{}}

	for i := range files {
		p := "part-" + strconv.Itoa(i) + ".bin"
		f.paths = append(f.paths, p)
		// A held PATCH has sent half. The rest must be over 256 KiB, or net/http
		// waits for it when an interrupted request closes its body.
		f.data[p] = bytes.Repeat([]byte{byte(i + 1)}, 1<<20)
	}

	return f
}

func waitStreams(t *testing.T, u *uploads, n int) {
	t.Helper()

	require.Eventually(t, func() bool { return len(u.streams) == n }, 10*time.Second, 10*time.Millisecond,
		"expected %d PATCHes in service", n)
}

// A PATCH past the limit is refused before its body is read; every way a
// PATCH can end gives its slot back. Shutdown and a lost lease end all of this
// process's PATCHes at once.
func TestUpload_PatchStreamLimit(t *testing.T) {
	type env struct {
		u       *uploads
		backend *killableBackend
		held    []*heldPatch
		rest    []byte
	}

	ends := map[string]struct {
		end  func(t *testing.T, e env)
		left int
	}{
		"success": {func(t *testing.T, e env) {
			_, err := e.held[0].pw.Write(e.rest)
			require.NoError(t, err)
			assert.Equal(t, http.StatusNoContent, e.held[0].wait(t))
		}, DefaultUploadStreams - 1},
		"client disconnect": {func(t *testing.T, e env) {
			e.held[0].pw.CloseWithError(errors.New("tab closed"))
			assert.Equal(t, 0, e.held[0].wait(t), "the client gave up on the request")
		}, DefaultUploadStreams - 1},
		"shutdown": {func(t *testing.T, e env) {
			e.u.stopper.Stop()

			for _, p := range e.held {
				assert.Equal(t, http.StatusServiceUnavailable, p.wait(t))
			}
		}, 0},
		"lease lost": {func(t *testing.T, e env) {
			e.backend.kill(e.u.owner)

			for _, p := range e.held {
				assert.NotEqual(t, http.StatusNoContent, p.wait(t))
			}
		}, 0},
	}

	for name, tc := range ends {
		t.Run(name, func(t *testing.T) {
			if tc.left == 0 && raceEnabled {
				// tusd v2.8.0 races on its own interrupt path: writeChunk sets
				// ctx.body while the cancel goroutine reads it.
				t.Skip("upstream data race in tusd when PATCHes are interrupted")
			}

			backend := newKillableBackend()
			store := newUploadStore(t, v1.BentoMLModelRegistryType)
			srv, u := store.serve(t, lease.NewClient(backend))
			u.stopper = lifecycle.NewStopper()

			f := streamsFixture(5)
			id := createSession(t, srv, f.createBody("m", "v1", false))

			locations := make([]string, len(f.paths))
			for i, p := range f.paths {
				resp := tusCreate(t, srv, id, p, len(f.data[p]))
				require.Equal(t, http.StatusCreated, resp.StatusCode, p)
				locations[i] = srv.URL + resp.Header.Get("Location")
			}

			half := len(f.data[f.paths[0]]) / 2
			held := make([]*heldPatch, DefaultUploadStreams)

			for i := range held {
				data := f.data[f.paths[i]]
				held[i] = startPatch(t, locations[i], len(data), data[:half])
				waitStreams(t, u, i+1)
			}

			assertRefused(t, locations[3], f.data[f.paths[3]])

			// Nothing of the refused body was written, and HEAD is not limited. A
			// HEAD of a file being written would interrupt its PATCH.
			assert.Equal(t, 0, tusHead(t, locations[3]))

			tc.end(t, env{u: u, backend: backend, held: held, rest: f.data[f.paths[0]][half:]})
			waitStreams(t, u, tc.left)

			if tc.left == 0 {
				return
			}

			// The freed slot takes the next PATCH.
			resp := tusPatch(t, locations[3], 0, f.data[f.paths[3]])
			assert.Equal(t, http.StatusNoContent, resp.StatusCode)
			waitStreams(t, u, tc.left)
		})
	}
}

// A PATCH refused by tusd or by the session checks gives its slot back too.
func TestUpload_PatchStreamLimitReleasedOnError(t *testing.T) {
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srv, u := store.serve(t, lease.NewClient(lease.NewInMemory()))

	f := streamsFixture(1)
	id := createSession(t, srv, f.createBody("m", "v1", false))
	resp := tusCreate(t, srv, id, f.paths[0], len(f.data[f.paths[0]]))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	location := srv.URL + resp.Header.Get("Location")

	for range DefaultUploadStreams + 1 {
		patch := tusPatch(t, location, 7, f.data[f.paths[0]][7:])
		assert.Equal(t, http.StatusConflict, patch.StatusCode, "ERR_MISMATCHED_OFFSET")

		patch = tusPatch(t, srv.URL+uploadsPath+"/missing/files/0", 0, []byte("x"))
		assert.Equal(t, http.StatusNotFound, patch.StatusCode)
	}

	assert.Empty(t, u.streams)
	assert.Equal(t, http.StatusNoContent, tusPatch(t, location, 0, f.data[f.paths[0]]).StatusCode)
}

func TestUpload_PatchStreamsSetting(t *testing.T) {
	for set, want := range map[int]int{0: DefaultUploadStreams, -1: DefaultUploadStreams, 8: 8} {
		u := newUploads(&Dependencies{Leases: lease.NewClient(lease.NewInMemory()), UploadStreams: set})
		assert.Equal(t, want, cap(u.streams), set)
	}
}

func assertRefused(t *testing.T, url string, data []byte) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(data))
	require.NoError(t, err)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "5", resp.Header.Get("Retry-After"))

	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.Equal(t, reasonTooManyUploads, body["reason"])
}
