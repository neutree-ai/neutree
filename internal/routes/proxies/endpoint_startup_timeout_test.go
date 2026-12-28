package proxies

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	v1 "github.com/neutree-ai/neutree/api/v1"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestEndpointValidationStartupTimeout(t *testing.T) {
	const patchPath = "/endpoints?metadata->>name=eq.endpoint&metadata->>workspace=eq.team-a"

	body := func(value string) string {
		return fmt.Sprintf(`{
			"metadata": {"name": "endpoint", "workspace": "team-a"},
			"spec": {
				"cluster": "cluster-a",
				"engine": {"engine": "vllm", "version": "v0.1"},
				"model": {"registry": "hf", "name": "m"},
				"replicas": {"num": 1},
				"deployment_options": {"startup_timeout_seconds": %s}
			}
		}`, value)
	}

	cases := []struct {
		name    string
		method  string
		stored  any
		body    string
		wantErr string
	}{
		{name: "create with a valid value", method: http.MethodPost, body: body("300")},
		{name: "create with zero", method: http.MethodPost, body: body("0"), wantErr: "got 0"},
		{name: "create with text", method: http.MethodPost, body: body(`"abc"`), wantErr: "got abc"},
		{name: "patch to a numeric string", method: http.MethodPatch, stored: float64(1200), body: body(`"300"`)},
		{name: "patch to a negative value", method: http.MethodPatch, stored: float64(1200), body: body("-1"), wantErr: "got -1"},
		{name: "patch to null", method: http.MethodPatch, stored: float64(1200), body: body("null"), wantErr: "must be a positive integer"},
		{name: "patch keeps a stored invalid value", method: http.MethodPatch, stored: float64(0), body: body("0")},
		{name: "patch without spec on a stored invalid value", method: http.MethodPatch, stored: float64(0),
			body: `{"metadata": {"name": "endpoint", "workspace": "team-a"}}`},
		{name: "patch replaces one invalid value with another", method: http.MethodPatch, stored: float64(0), body: body("-1"), wantErr: "got -1"},
		{name: "patch repairs a stored invalid value", method: http.MethodPatch, stored: float64(0), body: body("600")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registries := &storagemocks.MockStorage{}
			registries.On("ListModelRegistry", mock.Anything).Return([]v1.ModelRegistry{{}}, nil)

			store := &fakeClusterStorage{
				MockStorage: registries,
				clusters:    []v1.Cluster{*clusterWithoutNVIDIAGPUProducts()},
			}
			path := "/endpoints"

			if tc.method == http.MethodPatch {
				endpoint := endpointWithVGPU("cluster-a", "team-a")
				endpoint.Spec.DeploymentOptions = map[string]any{v1.StartupTimeoutSecondsKey: tc.stored}
				store.endpoints = []v1.Endpoint{*endpoint}
				path = patchPath
			}

			recorder, handlerCalled := runEndpointVGPUValidationWithPath(tc.method, path, tc.body, store)

			if tc.wantErr == "" {
				assert.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
				assert.True(t, handlerCalled)

				return
			}

			assert.Equal(t, http.StatusBadRequest, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"10379"`)
			assert.Contains(t, recorder.Body.String(), tc.wantErr)
			assert.False(t, handlerCalled)
		})
	}
}
