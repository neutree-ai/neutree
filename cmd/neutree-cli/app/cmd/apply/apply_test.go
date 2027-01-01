package apply

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/cmd/neutree-cli/app/cmd/global"
)

const catalogHeader = `apiVersion: v1
kind: ModelCatalog
metadata:
  name: cat
  workspace: default
`

const catalogSpec = `spec:
  model:
    registry: huggingface
    name: org/a
`

func TestApplyExistingResource(t *testing.T) {
	tests := []struct {
		name         string
		yaml         string
		forceUpdate  bool
		contentRange string
		wantPatches  int
		wantOutput   string
		wantErr      bool
	}{
		{
			name:         "valid force update",
			yaml:         catalogHeader + catalogSpec,
			forceUpdate:  true,
			contentRange: "0-0/*",
			wantPatches:  1,
			wantOutput:   "updated",
		},
		{
			name:         "metadata-only force update",
			yaml:         catalogHeader,
			forceUpdate:  true,
			contentRange: "0-0/*",
			wantPatches:  1,
			wantOutput:   "updated",
		},
		{
			name:        "force update with null spec",
			yaml:        catalogHeader + "spec: null\n",
			forceUpdate: true,
			wantOutput:  "failed (spec is null",
			wantErr:     true,
		},
		{
			name:        "force update with blank spec",
			yaml:        catalogHeader + "spec:\n",
			forceUpdate: true,
			wantOutput:  "failed (spec is null",
			wantErr:     true,
		},
		{
			name:         "force update that matches no row",
			yaml:         catalogHeader + catalogSpec,
			forceUpdate:  true,
			contentRange: "*/*",
			wantPatches:  1,
			wantOutput:   "was not updated",
			wantErr:      true,
		},
		{
			name:         "workspace has no spec to lose",
			yaml:         "apiVersion: v1\nkind: Workspace\nmetadata:\n  name: ws\nspec: null\n",
			forceUpdate:  true,
			contentRange: "0-0/*",
			wantPatches:  1,
			wantOutput:   "updated",
		},
		{
			name:       "plain apply skips",
			yaml:       catalogHeader + catalogSpec,
			wantOutput: "skipped (already exists)",
		},
		{
			name:       "plain apply skips a null spec",
			yaml:       catalogHeader + "spec: null\n",
			wantOutput: "skipped (already exists)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := 0

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					patches++

					w.Header().Set("Content-Range", tt.contentRange)
					w.WriteHeader(http.StatusNoContent)

					return
				}

				_, _ = w.Write([]byte(`[{"id": 1}]`))
			}))
			defer server.Close()

			global.ServerURL, global.APIKey = server.URL, "test"

			t.Cleanup(func() { global.ServerURL, global.APIKey = "", "" })

			file := filepath.Join(t.TempDir(), "r.yaml")
			require.NoError(t, os.WriteFile(file, []byte(tt.yaml), 0o600))

			var err error

			out := captureStdout(t, func() {
				err = runApply(&applyOptions{file: file, forceUpdate: tt.forceUpdate})
			})

			assert.Equal(t, tt.wantErr, err != nil, "error: %v", err)
			assert.Contains(t, out, tt.wantOutput)
			assert.Equal(t, tt.wantPatches, patches)
		})
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	stdout := os.Stdout
	os.Stdout = w

	defer func() { os.Stdout = stdout }()

	fn()
	require.NoError(t, w.Close())

	out, err := io.ReadAll(r)
	require.NoError(t, err)

	return string(out)
}
