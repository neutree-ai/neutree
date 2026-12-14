package models

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Workspace-scoped role assignments only match when the permission check carries
// the workspace from the URL, so push and pull must not check with an empty one.
func TestRoutes_PermissionCheckUsesPathWorkspace(t *testing.T) {
	tests := []struct {
		name           string
		method         string
		path           string
		wantPermission string
	}{
		{
			name:           "upload",
			method:         http.MethodPost,
			path:           "/workspaces/team-a/model_registries/test-registry/models",
			wantPermission: "model:push",
		},
		{
			name:           "download",
			method:         http.MethodGet,
			path:           "/workspaces/team-a/model_registries/test-registry/models/m1/download",
			wantPermission: "model:pull",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockStorage, _ := setupMocks(t)

			var got map[string]interface{}

			// Deny, so the request stops at the middleware.
			mockStorage.On("CallDatabaseFunction", "has_permission", mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) {
					got, _ = args.Get(1).(map[string]interface{})
					if result, ok := args.Get(2).(*bool); ok {
						*result = false
					}
				}).Return(nil)

			engine := newRoutedEngine(t, &Dependencies{Storage: mockStorage})

			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, nil))

			assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			require.NotNil(t, got)
			assert.Equal(t, "team-a", got["workspace"])
			assert.Equal(t, tt.wantPermission, got["required_permission"])
		})
	}
}
