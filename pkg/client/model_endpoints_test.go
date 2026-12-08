package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestEndpointsUsing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/endpoints", r.URL.Path)
		assert.Equal(t, "eq.nfs", r.URL.Query().Get("spec->model->>registry"))
		assert.Equal(t, "eq.qwen3", r.URL.Query().Get("spec->model->>name"))
		assert.Equal(t, "is.null", r.URL.Query().Get("metadata->>deletion_timestamp"))

		model := func(version string) *v1.EndpointSpec {
			return &v1.EndpointSpec{Model: &v1.ModelSpec{Registry: "nfs", Name: "qwen3", Version: version}}
		}

		_ = json.NewEncoder(w).Encode([]v1.Endpoint{
			{Metadata: &v1.Metadata{Name: "pinned"}, Spec: model("v1")},
			{Metadata: &v1.Metadata{Name: "other"}, Spec: model("v2")},
			{Metadata: &v1.Metadata{Name: "follows-latest"}, Spec: model("")},
		})
	}))
	defer server.Close()

	users, err := NewClient(server.URL).Models.EndpointsUsing("default", "nfs", "qwen3", "v1")
	require.NoError(t, err)
	assert.Equal(t, []string{"pinned", "follows-latest"}, users)
}
