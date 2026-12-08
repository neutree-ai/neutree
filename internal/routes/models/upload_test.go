package models

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
	model_registry_mocks "github.com/neutree-ai/neutree/internal/model_registry/mocks"
	"github.com/neutree-ai/neutree/pkg/storage/mocks"
)

// uploadStore is a file registry rooted at a temp directory.
type uploadStore struct {
	*model_registry_mocks.MockModelRegistry
	home    string
	storage *mocks.MockStorage
	// onListEndpoint, if set before the first request, runs on every endpoint
	// listing, e.g. to hold a complete before it publishes.
	onListEndpoint func()
}

func (s *uploadStore) UploadRoot() (string, error) { return s.home, nil }

func (s *uploadStore) CleanupUploads(time.Time, time.Duration) error { return nil }

func (s *uploadStore) GetModelVersion(name, version string) (*v1.ModelVersion, error) {
	m, err := bentoml.GetModelDetail(s.home, name, version)
	if err != nil {
		return nil, err
	}

	return &v1.ModelVersion{Name: m.Version, Size: m.Size}, nil
}

const uploadsPath = "/api/v1/workspaces/default/model_registries/test-registry/uploads"

// testLeaseOptions keep release requests and losses quick to notice.
var testLeaseOptions = lease.HoldOptions{TTL: 2 * time.Second, RenewInterval: 50 * time.Millisecond, PollInterval: 50 * time.Millisecond}

func setupUploads(t *testing.T, registryType v1.ModelRegistryType) (*httptest.Server, *uploadStore) {
	t.Helper()

	store := newUploadStore(t, registryType)
	srv, _ := store.serve(t, lease.NewClient(lease.NewInMemory()))

	return srv, store
}

// serve starts a replica of the upload API over the store.
func (s *uploadStore) serve(t *testing.T, leases *lease.Client) (*httptest.Server, *uploads) {
	t.Helper()

	u := newUploads(&Dependencies{Storage: s.storage, Leases: leases})
	u.locker.opts = testLeaseOptions
	u.tus = newTusHandler(u.locker)

	engine := gin.New()
	u.register(engine.Group("/api/v1/workspaces/:workspace/model_registries/:registry/uploads"))

	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)

	return srv, u
}

func newUploadStore(t *testing.T, registryType v1.ModelRegistryType) *uploadStore {
	t.Helper()
	gin.SetMode(gin.TestMode)

	reg := &model_registry_mocks.MockModelRegistry{}
	reg.On("Connect").Return(nil).Maybe()
	reg.On("Disconnect").Return(nil).Maybe()

	store := &uploadStore{MockModelRegistry: reg, home: t.TempDir()}

	orig := model_registry.NewModelRegistry
	model_registry.NewModelRegistry = func(r *v1.ModelRegistry) (model_registry.ModelRegistry, error) {
		if r.Spec.Type != v1.BentoMLModelRegistryType {
			return reg, nil
		}

		return store, nil
	}

	t.Cleanup(func() { model_registry.NewModelRegistry = orig })

	store.storage = &mocks.MockStorage{}
	store.storage.On("ListEndpoint", mock.Anything).Return([]v1.Endpoint{}, nil).Run(func(mock.Arguments) {
		if store.onListEndpoint != nil {
			store.onListEndpoint()
		}
	}).Maybe()
	store.storage.On("ListModelRegistry", mock.Anything).Return([]v1.ModelRegistry{{
		ID:       7,
		Metadata: &v1.Metadata{Name: "test-registry", Workspace: "default"},
		Spec:     &v1.ModelRegistrySpec{Type: registryType, Url: "file:///unused"},
	}}, nil)

	return store
}

func safetensors(dataLen int, seed byte) []byte {
	header, _ := json.Marshal(map[string]any{
		"w": map[string]any{"dtype": "U8", "shape": []int{dataLen}, "data_offsets": []int{0, dataLen}},
	})

	out := make([]byte, 8, 8+len(header)+dataLen)
	binary.LittleEndian.PutUint64(out, uint64(len(header)))
	out = append(out, header...)

	for i := 0; i < dataLen; i++ {
		out = append(out, byte(i)*seed)
	}

	return out
}

type uploadFixture struct {
	paths []string
	data  map[string][]byte
}

func newFixture() uploadFixture {
	f := uploadFixture{data: map[string][]byte{
		"config.json":           []byte(`{"model_type":"qwen3"}`),
		"tokenizer_config.json": []byte(`{}`),
		"model.safetensors":     safetensors(2<<20, 7),
	}}
	f.paths = []string{"config.json", "tokenizer_config.json", "model.safetensors"}

	return f
}

func (f uploadFixture) createBody(name, version string, force bool) string {
	files := make([]bentoml.UploadFile, 0, len(f.paths))
	for _, p := range f.paths {
		files = append(files, bentoml.UploadFile{Path: p, Size: int64(len(f.data[p]))})
	}

	body, _ := json.Marshal(createUploadRequest{Name: name, Version: version, Force: force, Files: files})

	return string(body)
}

func doJSON(t *testing.T, method, url, body string) (*http.Response, map[string]any) {
	t.Helper()

	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	out := map[string]any{}
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &out)

	return resp, out
}

func createSession(t *testing.T, srv *httptest.Server, body string) string {
	t.Helper()

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath, body)
	require.Equal(t, http.StatusCreated, resp.StatusCode, out)

	return out["id"].(string)
}

func tusCreate(t *testing.T, srv *httptest.Server, id, path string, size int) *http.Response {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, srv.URL+uploadsPath+"/"+id+"/files", nil)
	require.NoError(t, err)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Length", strconv.Itoa(size))
	req.Header.Set("Upload-Metadata", "path "+base64.StdEncoding.EncodeToString([]byte(path)))

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	return resp
}

func tusPatch(t *testing.T, url string, offset int, data []byte) *http.Response {
	t.Helper()

	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(data))
	require.NoError(t, err)
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", strconv.Itoa(offset))
	req.Header.Set("Content-Type", "application/offset+octet-stream")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	return resp
}

func tusHead(t *testing.T, url string) int {
	t.Helper()

	req, err := http.NewRequest(http.MethodHead, url, nil)
	require.NoError(t, err)
	req.Header.Set("Tus-Resumable", "1.0.0")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	offset, err := strconv.Atoi(resp.Header.Get("Upload-Offset"))
	require.NoError(t, err)

	return offset
}

// tusPatchCut sends a PATCH announcing all of data but closes the connection
// after sent bytes, like a browser tab closed mid-upload.
func tusPatchCut(t *testing.T, srv *httptest.Server, path string, data []byte, sent int) {
	t.Helper()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)

	w := bufio.NewWriter(conn)
	fmt.Fprintf(w, "PATCH %s HTTP/1.1\r\nHost: test\r\nTus-Resumable: 1.0.0\r\nUpload-Offset: 0\r\n"+
		"Content-Type: application/offset+octet-stream\r\nContent-Length: %d\r\n\r\n", path, len(data))
	_, err = w.Write(data[:sent])
	require.NoError(t, err)
	require.NoError(t, w.Flush())
	require.NoError(t, conn.Close())
}

func uploadWhole(t *testing.T, srv *httptest.Server, id string, f uploadFixture, skip string) {
	t.Helper()

	for _, p := range f.paths {
		if p == skip {
			continue
		}

		resp := tusCreate(t, srv, id, p, len(f.data[p]))
		require.Equal(t, http.StatusCreated, resp.StatusCode, p)

		patch := tusPatch(t, srv.URL+resp.Header.Get("Location"), 0, f.data[p])
		require.Equal(t, http.StatusNoContent, patch.StatusCode, p)
	}
}

// The session as one replica created it reads the same on another, before
// any file is created, once some are, and once a complete starts there.
func TestUpload_SessionReadsOnAnotherReplica(t *testing.T) {
	leases := lease.NewClient(lease.NewInMemory())
	store := newUploadStore(t, v1.BentoMLModelRegistryType)
	srvA, _ := store.serve(t, leases)
	srvB, _ := store.serve(t, leases)

	f := newFixture()
	id := createSession(t, srvA, f.createBody("m", "v1", false))

	resp, out := doJSON(t, http.MethodGet, srvB.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseUploading), out["phase"])
	assert.NotContains(t, out, "completion", "the placeholder record is not reported")

	files, _ := out["files"].([]any)
	require.Len(t, files, len(f.paths))

	for _, file := range files {
		assert.Equal(t, false, file.(map[string]any)["created"])
	}

	created := tusCreate(t, srvA, id, "config.json", len(f.data["config.json"]))
	require.Equal(t, http.StatusCreated, created.StatusCode)
	assert.Equal(t, 0, tusHead(t, srvB.URL+created.Header.Get("Location")))

	uploadWhole(t, srvB, id, f, "config.json")
	patch := tusPatch(t, srvB.URL+created.Header.Get("Location"), 0, f.data["config.json"])
	require.Equal(t, http.StatusNoContent, patch.StatusCode)

	out = completeUpload(t, srvA, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)

	resp, out = doJSON(t, http.MethodGet, srvB.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"])
}

// A session created by an earlier version of the server is uploaded and
// completed as before.
func TestUpload_SessionFromEarlierVersion(t *testing.T) {
	srv, store := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	earlierLayout(t, store.home, id)

	resp, out := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseUploading), out["phase"])

	uploadWhole(t, srv, id, f, "")

	out = completeUpload(t, srv, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
	assert.DirExists(t, bentoml.ModelDir(store.home, "m", "v1"))
}

func TestUpload_EndToEnd(t *testing.T) {
	srv, store := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()

	id := createSession(t, srv, f.createBody("Qwen3", "v1", false))

	// The largest file is cut mid-PATCH, then resumed from the offset HEAD reports.
	uploadWhole(t, srv, id, f, "model.safetensors")

	weights := f.data["model.safetensors"]
	resp := tusCreate(t, srv, id, "model.safetensors", len(weights))
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	location := resp.Header.Get("Location")
	assert.Equal(t, uploadsPath+"/"+id+"/files/2", location, "Location is a path under the request's own")

	tusPatchCut(t, srv, location, weights, len(weights)/3)

	// Polled without a lock: a HEAD would interrupt the PATCH before it read anything.
	require.Eventually(t, func() bool { return fileStarted(srv, location) }, 5*time.Second, 20*time.Millisecond)

	offset := tusHead(t, srv.URL+location)
	require.Greater(t, offset, 0)
	require.Less(t, offset, len(weights))

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, reasonUploadIncomplete, out["reason"])

	patch := tusPatch(t, srv.URL+location, offset, weights[offset:])
	require.Equal(t, http.StatusNoContent, patch.StatusCode)

	resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, true, out["complete"])

	out = completeUpload(t, srv, id, "")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
	result, _ := out["result"].(map[string]any)
	assert.Equal(t, "qwen3", result["name"])

	modelDir := bentoml.ModelDir(store.home, "qwen3", "v1")
	got, err := os.ReadFile(filepath.Join(modelDir, "model.safetensors"))
	require.NoError(t, err)
	assert.Equal(t, weights, got)

	record, err := os.ReadFile(filepath.Join(modelDir, ".neutree", "checksums", "model.safetensors.json"))
	require.NoError(t, err)

	sum := sha256.Sum256(weights)
	assert.JSONEq(t, `{"algorithm":"sha256","hash":"`+hex.EncodeToString(sum[:])+`"}`, string(record))

	// The same version again is refused up front.
	resp, out = doJSON(t, http.MethodPost, srv.URL+uploadsPath, f.createBody("qwen3", "v1", false))
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, reasonAlreadyExists, out["reason"])

	// The session stays as the record of the result until cleanup.
	resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"])
	assert.Equal(t, true, out["complete"])

	resp, out = doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "completing again answers with the result")
	assert.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"])

	patch = tusPatch(t, srv.URL+location, 0, weights)
	assert.Equal(t, http.StatusConflict, patch.StatusCode, "a published session takes no more data")
}

// completeUpload asks for a complete and waits for it to end.
func completeUpload(t *testing.T, srv *httptest.Server, id, body string) map[string]any {
	t.Helper()

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath+"/"+id+"/complete", body)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, out)
	assert.Equal(t, string(bentoml.UploadPhaseCompleting), out["phase"])

	return waitComplete(t, srv, id)
}

func waitComplete(t *testing.T, srv *httptest.Server, id string) map[string]any {
	t.Helper()

	var out map[string]any

	require.Eventually(t, func() bool {
		var resp *http.Response
		resp, out = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")

		return resp.StatusCode == http.StatusOK && out["phase"] != string(bentoml.UploadPhaseCompleting)
	}, 10*time.Second, 20*time.Millisecond)

	return out
}

func TestUpload_ForceAtComplete(t *testing.T) {
	srv, _ := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()

	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "")
	out := completeUpload(t, srv, id, "")
	require.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)

	resp, _ := doJSON(t, http.MethodPost, srv.URL+uploadsPath, f.createBody("m", "v1", false))
	require.Equal(t, http.StatusConflict, resp.StatusCode)

	id = createSession(t, srv, f.createBody("m", "v1", true))
	uploadWhole(t, srv, id, f, "")
	out = completeUpload(t, srv, id, `{"force":true}`)
	require.Equal(t, string(bentoml.UploadPhaseCompleted), out["phase"], out)
}

// earlierLayout rewrites session id as an earlier version of the server
// created it: no files, markers or completion record until they are needed.
func earlierLayout(t *testing.T, home, id string) {
	t.Helper()

	dir := filepath.Join(home, ".staging", "upload-"+id)
	manifestPath := filepath.Join(dir, "manifest.json")

	data, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	require.Equal(t, true, m["precreated"])
	delete(m, "precreated")

	data, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifestPath, data, 0o644))

	require.NoError(t, os.RemoveAll(filepath.Join(dir, "pending")))
	require.NoError(t, os.Remove(filepath.Join(dir, "completion.json")))

	files, _ := m["files"].([]any)
	for _, f := range files {
		require.NoError(t, os.Remove(filepath.Join(dir, "tree", filepath.FromSlash(f.(map[string]any)["path"].(string)))))
	}
}

// Both layouts keep the tus contract: a file is found only once created, and
// created once.
func TestUpload_TusCreateValidatesAgainstManifest(t *testing.T) {
	for _, layout := range []string{"current", "earlier"} {
		t.Run(layout, func(t *testing.T) {
			testTusCreateValidatesAgainstManifest(t, layout == "earlier")
		})
	}
}

func testTusCreateValidatesAgainstManifest(t *testing.T, earlier bool) {
	srv, store := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))

	if earlier {
		earlierLayout(t, store.home, id)
	}

	head, err := http.NewRequest(http.MethodHead, srv.URL+uploadsPath+"/"+id+"/files/0", nil)
	require.NoError(t, err)
	head.Header.Set("Tus-Resumable", "1.0.0")
	headResp, err := http.DefaultClient.Do(head)
	require.NoError(t, err)
	headResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, headResp.StatusCode, "HEAD of a file not created yet")

	resp := tusCreate(t, srv, id, "not-listed.bin", 3)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "a file outside the manifest")

	resp = tusCreate(t, srv, id, "config.json", len(f.data["config.json"])+1)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "a size other than the manifest's")

	resp = tusCreate(t, srv, id, "config.json", len(f.data["config.json"]))
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	resp = tusCreate(t, srv, id, "config.json", len(f.data["config.json"]))
	assert.Equal(t, http.StatusConflict, resp.StatusCode, "a file is created once and then resumed")

	patch := tusPatch(t, srv.URL+uploadsPath+"/"+id+"/files/1", 0, []byte("{}"))
	assert.Equal(t, http.StatusNotFound, patch.StatusCode, "a file not created yet")

	patch = tusPatch(t, srv.URL+uploadsPath+"/"+id+"/files/99", 0, []byte("{}"))
	assert.Equal(t, http.StatusNotFound, patch.StatusCode, "an index outside the manifest")

	patch = tusPatch(t, srv.URL+uploadsPath+"/"+id+"/files/0", 0, []byte(`{"model_type":"qwen3"}xx`))
	assert.Equal(t, http.StatusRequestEntityTooLarge, patch.StatusCode, "more bytes than the file has")

	resp = tusCreate(t, srv, "0190a7e2-0000-7000-8000-000000000000", "config.json", 2)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "an unknown session")
}

func TestUpload_CreateValidation(t *testing.T) {
	srv, _ := setupUploads(t, v1.BentoMLModelRegistryType)

	for name, body := range map[string]string{
		"bad json":     `{`,
		"bad name":     `{"name":"Bad Name!","version":"v1","files":[{"path":"a","size":1}]}`,
		"escaping":     `{"name":"m","version":"v1","files":[{"path":"../a","size":1}]}`,
		"absolute":     `{"name":"m","version":"v1","files":[{"path":"/a","size":1}]}`,
		"duplicate":    `{"name":"m","version":"v1","files":[{"path":"a","size":1},{"path":"a","size":1}]}`,
		"no files":     `{"name":"m","version":"v1","files":[]}`,
		"reserved dir": `{"name":"m","version":"v1","files":[{"path":".neutree/checksums/a.json","size":1}]}`,
	} {
		resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath, body)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
		assert.Equal(t, reasonInvalid, out["reason"], name)
	}
}

func TestUpload_OnlyFileRegistries(t *testing.T) {
	srv, _ := setupUploads(t, v1.HuggingFaceModelRegistryType)

	resp, out := doJSON(t, http.MethodPost, srv.URL+uploadsPath, newFixture().createBody("m", "v1", false))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, reasonNotSupported, out["reason"])
}

func TestUpload_SessionBelongsToItsRegistry(t *testing.T) {
	srv, store := setupUploads(t, v1.BentoMLModelRegistryType)

	session, err := bentoml.CreateUploadSession(store.home, bentoml.UploadManifest{
		Workspace: "default", Registry: "another-registry", Name: "m", Version: "v1",
		Files: []bentoml.UploadFile{{Path: "a", Size: 1}},
	})
	require.NoError(t, err)

	resp, _ := doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+session.Manifest.ID, "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp = tusCreate(t, srv, session.Manifest.ID, "a", 1)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestUpload_Delete(t *testing.T) {
	srv, store := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))
	uploadWhole(t, srv, id, f, "model.safetensors")

	req, err := http.NewRequest(http.MethodDelete, srv.URL+uploadsPath+"/"+id, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	entries, err := os.ReadDir(filepath.Join(store.home, ".staging"))
	require.NoError(t, err)
	assert.Empty(t, entries)

	resp, _ = doJSON(t, http.MethodGet, srv.URL+uploadsPath+"/"+id, "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// Delete interrupts a PATCH still writing instead of waiting for it.
func TestUpload_DeleteInterruptsPatch(t *testing.T) {
	srv, _ := setupUploads(t, v1.BentoMLModelRegistryType)
	f := newFixture()
	id := createSession(t, srv, f.createBody("m", "v1", false))

	resp := tusCreate(t, srv, id, "model.safetensors", len(f.data["model.safetensors"]))
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPatch, srv.URL+resp.Header.Get("Location"), pr)
	require.NoError(t, err)
	req.ContentLength = int64(len(f.data["model.safetensors"]))
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")

	done := make(chan struct{})

	go func() {
		defer close(done)

		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()

	_, err = pw.Write(f.data["model.safetensors"][:1<<20+100])
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return fileStarted(srv, resp.Header.Get("Location"))
	}, 5*time.Second, 20*time.Millisecond)

	del, err := http.NewRequest(http.MethodDelete, srv.URL+uploadsPath+"/"+id, nil)
	require.NoError(t, err)

	start := time.Now()
	delResp, err := http.DefaultClient.Do(del)
	require.NoError(t, err)
	delResp.Body.Close()
	assert.Equal(t, http.StatusNoContent, delResp.StatusCode)
	assert.Less(t, time.Since(start), testLeaseOptions.TTL, "the PATCH let go at once")

	pw.Close()
	<-done
}

// fileStarted reports whether the file at location (index 2) has data, read
// from the session status, which takes no lock.
func fileStarted(srv *httptest.Server, location string) bool {
	resp, err := http.Get(srv.URL + strings.TrimSuffix(location, "/files/2"))
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	var out uploadSessionResponse
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return false
	}

	return len(out.Files) == 3 && out.Files[2].Offset > 0
}
