package model

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// modelServer serves one registry holding the given models and counts the
// requests it receives. An empty contentRange leaves the total unknown.
func modelServer(t *testing.T, models, contentRange string) *atomic.Int32 {
	t.Helper()

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			if contentRange != "" {
				w.Header().Set("Content-Range", contentRange)
			}

			_, _ = w.Write([]byte(models))
		case strings.Contains(r.URL.Path, "/models/"):
			_, _ = w.Write([]byte(`{"name":"v1"}`))
		default:
			_, _ = w.Write([]byte(`[{"id":1,"metadata":{"name":"default","workspace":"default"},"spec":{"type":"bentoml"}}]`))
		}
	}))
	t.Cleanup(server.Close)
	useServer(t, server.URL)

	return &requests
}

func runModelCommand(args ...string) (stdout, stderr string, err error) {
	var out, errOut bytes.Buffer

	cmd := NewModelCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.Execute()

	return out.String(), errOut.String(), err
}

func TestListSummarisesThePageOnStderrInEveryFormat(t *testing.T) {
	const twoModels = `[{"name":"a","versions":[{"name":"v1"}]},{"name":"b","versions":[{"name":"v1"}]}]`

	pages := []struct {
		name         string
		models       string
		contentRange string
		count        int
		want         string
	}{
		{"known total", twoModels, "0-1/252", 2, "Showing models 1-2 (total: 252)\n"},
		{"unknown total", twoModels, "", 2, "Showing models 1-2 (total: unknown)\n"},
		{"empty page", `[]`, "*/0", 0, "No models shown (total: 0)\n"},
	}

	// Each parser fails on a stdout that holds anything besides the listing.
	parsers := map[string]func(*testing.T, string) int{
		outputTable: func(_ *testing.T, out string) int {
			return strings.Count(out, "\n") - 1
		},
		outputJSON: func(t *testing.T, out string) int {
			var models []v1.GeneralModel
			require.NoError(t, json.Unmarshal([]byte(out), &models))

			return len(models)
		},
		outputYAML: func(t *testing.T, out string) int {
			var models []map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(out), &models))

			return len(models)
		},
	}

	for _, page := range pages {
		for format, count := range parsers {
			t.Run(page.name+"/"+format, func(t *testing.T) {
				modelServer(t, page.models, page.contentRange)

				stdout, stderr, err := runModelCommand("list", "-o", format)
				require.NoError(t, err)
				require.Equal(t, page.want, stderr)
				require.Equal(t, page.count, count(t, stdout))
			})
		}
	}
}

func TestUnsupportedOutputFormatSendsNoRequest(t *testing.T) {
	commands := map[string][]string{
		"list": {"list"},
		"get":  {"get", "demo:v1"},
	}

	for name, args := range commands {
		for _, format := range []string{"toml", "JSON", ""} {
			t.Run(name+"/"+format, func(t *testing.T) {
				requests := modelServer(t, `[]`, "")

				stdout, stderr, err := runModelCommand(append(args, "--output="+format)...)
				require.Error(t, err)
				require.Empty(t, stdout)
				require.Contains(t, stderr, `invalid argument "`+format+`" for "-o, --output" flag`)
				require.Contains(t, stderr, "must be one of: table, json, yaml")
				require.Zero(t, requests.Load())
			})
		}

		// The counter above only means something if a valid format moves it.
		t.Run(name+"/valid", func(t *testing.T) {
			requests := modelServer(t, `[]`, "")

			_, _, err := runModelCommand(append(args, "-o", outputJSON)...)
			require.NoError(t, err)
			require.NotZero(t, requests.Load())
		})
	}
}
