package models

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
	model_registry_mocks "github.com/neutree-ai/neutree/internal/model_registry/mocks"
	"github.com/neutree-ai/neutree/pkg/storage/mocks"
)

// inboxStore is an NFS registry whose mount is a temp directory: the inbox
// calls run the real bentoml code, with a clock that makes every file settled.
type inboxStore struct {
	*model_registry_mocks.MockModelRegistry
	home string
	fail error
}

func (s *inboxStore) EnsureInbox() error { return bentoml.EnsureInbox(s.home) }

func (s *inboxStore) UploadRoot() (string, error) { return s.home, nil }

func (s *inboxStore) CleanupUploads(now time.Time) error { return bentoml.CleanupStore(s.home, now, 0) }

func (s *inboxStore) ListInbox(ctx context.Context) ([]bentoml.InboxEntry, error) {
	if s.fail != nil {
		return nil, s.fail
	}

	return bentoml.ListInbox(ctx, s.home)
}

func (s *inboxStore) ImportFromInbox(ctx context.Context, dir, name, version string, force bool) (*v1.ModelVersion, []bentoml.Problem, error) {
	if s.fail != nil {
		return nil, nil, s.fail
	}

	result, err := bentoml.ImportInbox(ctx, s.home, dir, name, version, force)
	if err != nil {
		return nil, nil, err
	}

	return &v1.ModelVersion{Name: result.Model.Version}, result.Warnings, nil
}

func setupInbox(t *testing.T, registryURL string) (*Dependencies, *inboxStore) {
	t.Helper()

	reg := &model_registry_mocks.MockModelRegistry{}
	reg.On("Connect").Return(nil).Maybe()
	reg.On("Disconnect").Return(nil).Maybe()

	store := &inboxStore{MockModelRegistry: reg, home: t.TempDir()}

	orig := model_registry.NewModelRegistry
	model_registry.NewModelRegistry = func(*v1.ModelRegistry) (model_registry.ModelRegistry, error) { return store, nil }

	t.Cleanup(func() { model_registry.NewModelRegistry = orig })

	registryType := v1.ModelRegistryType(v1.BentoMLModelRegistryType)
	if registryURL == "https://huggingface.co" {
		registryType = v1.ModelRegistryType(v1.HuggingFaceModelRegistryType)
	}

	mockStorage := &mocks.MockStorage{}
	mockStorage.On("ListEndpoint", mock.Anything).Return([]v1.Endpoint{}, nil).Maybe()
	mockStorage.On("ListModelRegistry", mock.Anything).Return([]v1.ModelRegistry{{
		ID:       7,
		Metadata: &v1.Metadata{Name: "test-registry", Workspace: "default"},
		Spec:     &v1.ModelRegistrySpec{Type: registryType, Url: registryURL},
	}}, nil)

	return &Dependencies{Storage: mockStorage}, store
}

func callInbox(t *testing.T, deps *Dependencies, dir, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	params := []gin.Param{{Key: "workspace", Value: "default"}, {Key: "registry", Value: "test-registry"}}

	if dir == "" && body == "" {
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/default/model_registries/test-registry/inbox", nil)
		c.Params = params
		listInbox(deps)(c)

		return w
	}

	c.Request = httptest.NewRequest(http.MethodPost, "/inbox/"+dir+"/import", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = append(params, gin.Param{Key: "dir", Value: dir})
	importInbox(deps)(c)

	return w
}

func writeInboxModel(t *testing.T, home, dir string) {
	t.Helper()

	path := filepath.Join(home, bentoml.InboxDirName, dir)
	require.NoError(t, os.MkdirAll(path, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(path, "qwen3-q4.gguf"), []byte("GGUF"), 0o644))
}

func reasonOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()

	var body struct {
		Reason string `json:"reason"`
	}

	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())

	return body.Reason
}

func TestInbox_OnlyNFSBentoML(t *testing.T) {
	for _, url := range []string{"file:///data/models", "https://huggingface.co"} {
		deps, store := setupInbox(t, url)
		writeInboxModel(t, store.home, "a")

		// Only the NFS store implements the inbox; any other client lacks it.
		plain := &model_registry_mocks.MockModelRegistry{}
		model_registry.NewModelRegistry = func(*v1.ModelRegistry) (model_registry.ModelRegistry, error) { return plain, nil }

		w := callInbox(t, deps, "", "")
		assert.Equal(t, http.StatusBadRequest, w.Code, url)

		w = callInbox(t, deps, "a", `{"name":"m","version":"v1"}`)
		assert.Equal(t, http.StatusBadRequest, w.Code, url)
		assert.Equal(t, reasonNotSupported, reasonOf(t, w))
	}
}

func TestInbox_ListAndImport(t *testing.T) {
	deps, store := setupInbox(t, "nfs://10.0.0.1/export")
	writeInboxModel(t, store.home, "a")
	writeInboxModel(t, store.home, "b")
	require.NoError(t, store.EnsureInbox())

	w := callInbox(t, deps, "", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var entries []bentoml.InboxEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &entries))
	require.Len(t, entries, 2)
	assert.True(t, entries[0].Ready)
	assert.Equal(t, bentoml.FormatGGUF, entries[0].Format)

	w = callInbox(t, deps, "a", `{"name":"qwen3","version":"V1"}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	var created importInboxResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	assert.Equal(t, "qwen3", created.Name)
	assert.Equal(t, "v1", created.Version)
	assert.NotNil(t, created.Warnings)

	w = callInbox(t, deps, "a", `{"name":"qwen3","version":"v2"}`)
	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())

	w = callInbox(t, deps, "b", `{"name":"qwen3","version":"v1"}`)
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, reasonAlreadyExists, reasonOf(t, w))

	// Version omitted: one is generated.
	w = callInbox(t, deps, "b", `{"name":"qwen3"}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
}

func TestInbox_ImportRejectsBadInput(t *testing.T) {
	deps, store := setupInbox(t, "nfs://10.0.0.1/export")
	writeInboxModel(t, store.home, "a")

	for _, tc := range []struct{ dir, body string }{
		{".incoming", `{"name":"m","version":"v1"}`},
		{"..", `{"name":"m","version":"v1"}`},
		{"a", `{"name":"m","version":"../x"}`},
		{"a", `{"name":"m","version":"latest"}`},
		{"a", `{"name":"m","version":"a:b"}`},
		{"a", `{"version":"v1"}`},
		{"a", `not json`},
	} {
		w := callInbox(t, deps, tc.dir, tc.body)
		assert.Equal(t, http.StatusBadRequest, w.Code, "%s %s: %s", tc.dir, tc.body, w.Body.String())
	}

	assert.DirExists(t, filepath.Join(store.home, bentoml.InboxDirName, "a"))
}

func TestInbox_CheckFailureIs422WithProblems(t *testing.T) {
	deps, store := setupInbox(t, "nfs://10.0.0.1/export")
	path := filepath.Join(store.home, bentoml.InboxDirName, "split")
	require.NoError(t, os.MkdirAll(path, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(path, "m-00001-of-00002.gguf"), []byte("GGUF"), 0o644))

	w := callInbox(t, deps, "split", `{"name":"m","version":"v1"}`)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())

	var body struct {
		Reason   string            `json:"reason"`
		Problems []bentoml.Problem `json:"problems"`
	}

	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, reasonCheckFailed, body.Reason)
	require.Len(t, body.Problems, 1)
	assert.Equal(t, bentoml.ProblemGGUFSplitMissing, body.Problems[0].Code)
}

func TestInbox_StorageErrors(t *testing.T) {
	deps, store := setupInbox(t, "nfs://10.0.0.1/export")

	store.fail = errors.Wrap(&fs.PathError{Op: "rename", Path: "inbox/a", Err: fs.ErrPermission}, "claim inbox/a")
	w := callInbox(t, deps, "a", `{"name":"m","version":"v1"}`)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, reasonPermissionDenied, reasonOf(t, w))
	assert.Contains(t, w.Body.String(), "NFS export")

	store.fail = errors.Wrap(model_registry.ErrStorageUnavailable, "gone")
	w = callInbox(t, deps, "", "")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	store.fail = errors.Wrap(bentoml.ErrImportInProgress, "inbox/a")
	w = callInbox(t, deps, "a", `{"name":"m","version":"v1"}`)
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, reasonImportInProgress, reasonOf(t, w))
}

func TestInbox_ConnectFailureIs503(t *testing.T) {
	deps, _ := setupInbox(t, "nfs://10.0.0.1/export")

	reg := &model_registry_mocks.MockModelRegistry{}
	reg.On("Connect").Return(errors.New("mount.nfs: Connection timed out"))
	store := &inboxStore{MockModelRegistry: reg}
	model_registry.NewModelRegistry = func(*v1.ModelRegistry) (model_registry.ModelRegistry, error) { return store, nil }

	w := callInbox(t, deps, "", "")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
}

func TestInbox_ForceReplacesUnusedVersion(t *testing.T) {
	deps, store := setupInbox(t, "nfs://10.0.0.1/export")
	writeInboxModel(t, store.home, "a")
	writeInboxModel(t, store.home, "b")

	w := callInbox(t, deps, "a", `{"name":"qwen3","version":"v1"}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	w = callInbox(t, deps, "b", `{"name":"qwen3","version":"v1","force":true}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	assert.NoDirExists(t, filepath.Join(store.home, bentoml.InboxDirName, "b"))
}

func TestInbox_ForceRefusedWhileInUse(t *testing.T) {
	deps, store := setupInbox(t, "nfs://10.0.0.1/export")
	writeInboxModel(t, store.home, "a")

	mockStorage, ok := deps.Storage.(*mocks.MockStorage)
	require.True(t, ok)

	mockStorage.ExpectedCalls = nil
	mockStorage.On("ListModelRegistry", mock.Anything).Return([]v1.ModelRegistry{{
		ID:       7,
		Metadata: &v1.Metadata{Name: "test-registry", Workspace: "default"},
		Spec:     &v1.ModelRegistrySpec{Type: v1.BentoMLModelRegistryType, Url: "nfs://10.0.0.1/export"},
	}}, nil)
	mockStorage.On("ListEndpoint", mock.Anything).Return([]v1.Endpoint{{
		Metadata: &v1.Metadata{Name: "serving", Workspace: "default"},
		Spec: &v1.EndpointSpec{Model: &v1.ModelSpec{
			Registry: "test-registry", Name: "qwen3", Version: v1.LatestVersion,
		}},
	}}, nil)

	w := callInbox(t, deps, "a", `{"name":"qwen3","version":"v1","force":true}`)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, reasonInUse, reasonOf(t, w))
	assert.DirExists(t, filepath.Join(store.home, bentoml.InboxDirName, "a"), "nothing was claimed")
}
