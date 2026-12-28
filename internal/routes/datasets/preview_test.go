package datasets

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	"github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func newRouter(store *mocks.MockStorage, allowed bool) *gin.Engine {
	gin.SetMode(gin.TestMode)

	store.On("CallDatabaseFunction", "has_permission", map[string]interface{}{
		"user_uuid": "user-123", "required_permission": "dataset:read", "workspace": "default",
	}, mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(2).(*bool) = allowed //nolint:errcheck
	}).Return(nil)

	router := gin.New()
	RegisterDatasetPreviewRoutes(router.Group("/api/v1"),
		[]gin.HandlerFunc{func(c *gin.Context) { c.Set("user_id", "user-123") }}, &Dependencies{Storage: store})

	return router
}

func get(router *gin.Engine, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/datasets/default/"+path, nil))

	return w
}

// requireError checks the status and the body shape that clients rely on.
func requireError(t *testing.T, w *httptest.ResponseRecorder, status int, what ...any) {
	t.Helper()

	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}

	require.Equal(t, status, w.Code, what...)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, strconv.Itoa(status), body.Code)
	assert.NotEmpty(t, body.Message)
}

func readyDataset(requests int) v1.Dataset {
	return v1.Dataset{
		ID:       5,
		Metadata: &v1.Metadata{Name: "peak", Workspace: "default"},
		Spec:     &v1.DatasetSpec{SourceType: v1.DatasetSourceAccessLog},
		Status:   &v1.DatasetStatus{Phase: v1.DatasetPhaseREADY, Summary: &v1.DatasetSummary{Requests: requests}},
	}
}

func compress(t *testing.T, lines string) []byte {
	t.Helper()

	var buf bytes.Buffer

	w, err := zstd.NewWriter(&buf)
	require.NoError(t, err)
	_, err = io.WriteString(w, lines)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	return buf.Bytes()
}

// serveContent answers read_dataset_content like the database, with line breaks
// in the base64, and counts the calls.
func serveContent(store *mocks.MockStorage, content []byte) *int {
	calls := 0

	store.On("CallDatabaseFunction", "read_dataset_content", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		calls++

		params := args.Get(1).(map[string]interface{}) //nolint:errcheck
		from := min(params["p_offset"].(int), len(content))
		to := min(from+params["p_length"].(int), len(content))

		var lines []string

		encoded := base64.StdEncoding.EncodeToString(content[from:to])
		for len(encoded) > 76 {
			lines, encoded = append(lines, encoded[:76]), encoded[76:]
		}

		out := strings.Join(append(lines, encoded), "\n")
		*args.Get(2).(**string) = &out //nolint:errcheck
	}).Return(nil).Maybe()

	return &calls
}

func TestPreviewPages(t *testing.T) {
	var lines strings.Builder

	const total = 150
	for i := range total {
		fmt.Fprintf(&lines, `{"text":"%d-%s","input_tokens":%d,"output_tokens":2,"shared_prefix_tokens":null,"timestamp_ms":%d}`+"\n",
			i, strings.Repeat("字", 300), i+1, i*10)
	}

	store := mocks.NewMockStorage(t)
	store.On("ListDataset", mock.Anything).Return([]v1.Dataset{readyDataset(total)}, nil)
	serveContent(store, compress(t, lines.String()))
	router := newRouter(store, true)

	for _, tt := range []struct {
		query        string
		first, count int
	}{
		{"", 0, 20},
		{"?offset=10&limit=5", 10, 5},
		{"?offset=140&limit=100", 140, 10},
		{"?limit=1000", 0, 100},
		{"?offset=150", 0, 0},
		{"?offset=9999999", 0, 0},
	} {
		t.Run("list "+tt.query, func(t *testing.T) {
			w := get(router, "peak/requests"+tt.query)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var list RequestList
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
			assert.Equal(t, total, list.Total)
			require.NotNil(t, list.Items)
			require.Len(t, list.Items, tt.count)

			for i, item := range list.Items {
				assert.Equal(t, tt.first+i, item.Index)
				assert.Equal(t, tt.first+i+1, item.InputTokens)
				assert.Equal(t, int64(tt.first+i)*10, *item.TimestampMs)
				assert.Nil(t, item.Text)
				assert.Len(t, []rune(*item.TextPreview), 200)
			}

			if tt.count > 0 {
				assert.Contains(t, w.Body.String(), `"shared_prefix_tokens":null`)
			}
		})
	}

	w := get(router, "peak/requests/149")
	require.Equal(t, http.StatusOK, w.Code)

	var item Request
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &item))
	assert.Equal(t, "149-"+strings.Repeat("字", 300), *item.Text)
	assert.Nil(t, item.TextPreview)

	requireError(t, get(router, "peak/requests/150"), http.StatusNotFound)

	for _, bad := range []string{"requests?offset=-1", "requests?offset=x", "requests?limit=0", "requests/-1", "requests/x"} {
		requireError(t, get(router, "peak/"+bad), http.StatusBadRequest, bad)
	}
}

func TestPreviewReadsOnlyTheNeededParts(t *testing.T) {
	// Random text, so that the compressed content spans several parts.
	random := make([]byte, 3000)
	source := rand.New(rand.NewSource(1)) //nolint:gosec

	var lines strings.Builder
	for range 1500 {
		source.Read(random)
		fmt.Fprintf(&lines, `{"text":%q,"input_tokens":1,"output_tokens":1}`+"\n", base64.StdEncoding.EncodeToString(random))
	}

	content := compress(t, lines.String())
	require.Greater(t, len(content), 3*contentChunkBytes)

	store := mocks.NewMockStorage(t)
	store.On("ListDataset", mock.Anything).Return([]v1.Dataset{readyDataset(1500)}, nil)
	calls := serveContent(store, content)
	router := newRouter(store, true)

	require.Equal(t, http.StatusOK, get(router, "peak/requests").Code)
	assert.Equal(t, 1, *calls)

	require.Equal(t, http.StatusOK, get(router, "peak/requests/1499").Code)
	assert.Greater(t, *calls, 4)
}

func TestPreviewBuiltin(t *testing.T) {
	entries, err := builtin.List()
	require.NoError(t, err)

	ds := readyDataset(entries[0].Summary.Requests)
	ds.Metadata.Name = entries[0].Name
	ds.Spec.SourceType = v1.DatasetSourceBuiltin

	store := mocks.NewMockStorage(t)
	store.On("ListDataset", mock.Anything).Return([]v1.Dataset{ds}, nil)

	w := get(newRouter(store, true), entries[0].Name+"/requests?limit=3")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var list RequestList
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	assert.Len(t, list.Items, 3)
}

func TestPreviewRefusals(t *testing.T) {
	store := mocks.NewMockStorage(t)
	router := newRouter(store, false)

	for _, path := range []string{"peak/requests", "peak/requests/0"} {
		requireError(t, get(router, path), http.StatusForbidden)
	}

	for _, phase := range []v1.DatasetPhase{v1.DatasetPhasePENDING, v1.DatasetPhaseBUILDING, v1.DatasetPhaseFAILED, v1.DatasetPhaseCANCELLED, v1.DatasetPhaseDELETED} {
		ds := readyDataset(1)
		ds.Status.Phase = phase

		store := mocks.NewMockStorage(t)
		store.On("ListDataset", mock.Anything).Return([]v1.Dataset{ds}, nil)
		requireError(t, get(newRouter(store, true), "peak/requests"), http.StatusConflict, phase)
	}

	store = mocks.NewMockStorage(t)
	store.On("ListDataset", mock.Anything).Return(nil, nil)
	requireError(t, get(newRouter(store, true), "peak/requests"), http.StatusNotFound)

	store = mocks.NewMockStorage(t)
	store.On("ListDataset", mock.Anything).Return([]v1.Dataset{readyDataset(1)}, nil)
	router = newRouter(store, true)
	store.On("CallDatabaseFunction", "read_dataset_content", mock.Anything, mock.Anything).Return(errors.New("secret detail"))

	w := get(router, "peak/requests")
	requireError(t, w, http.StatusInternalServerError)
	assert.NotContains(t, w.Body.String(), "secret detail")
}
