package model

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Range", "0-1/252")
			_, _ = w.Write([]byte(`[{"name":"a"},{"name":"b"}]`))

			return
		}

		_, _ = w.Write([]byte(`[{"id":1,"metadata":{"name":"default","workspace":"default"}}]`))
	}))
	t.Cleanup(server.Close)
	useServer(t, server.URL)

	wantStdout := map[string]string{
		outputTable: "NAME  VERSIONS  ALIAS  SIZE     CREATION_TIME\n" +
			"a     -         -      unknown  unknown\n" +
			"b     -         -      unknown  unknown\n",
		outputJSON: "[\n  {\n    \"name\": \"a\"\n  },\n  {\n    \"name\": \"b\"\n  }\n]\n",
		outputYAML: "- name: a\n- name: b\n",
	}

	for format, want := range wantStdout {
		t.Run(format, func(t *testing.T) {
			stdout, stderr, err := runModelCommand("list", "-o", format)
			require.NoError(t, err)
			require.Equal(t, want, stdout)
			require.Equal(t, "Showing models 1-2 (total: 252)\n", stderr)
		})
	}
}

func TestUnsupportedOutputFormatSendsNoRequest(t *testing.T) {
	url, paths := registryServer(t, "default", "bentoml", "file:///models")
	useServer(t, url)

	for _, args := range [][]string{{"list"}, {"get", "demo:v1"}} {
		for _, format := range []string{"toml", "JSON", ""} {
			t.Run(args[0]+"/"+format, func(t *testing.T) {
				stdout, stderr, err := runModelCommand(append(args, "--output="+format)...)
				require.Error(t, err)
				require.Empty(t, stdout)
				require.Contains(t, stderr, `invalid argument "`+format+`" for "-o, --output" flag`)
				require.Contains(t, stderr, "must be one of: table, json, yaml")
				require.Empty(t, paths())
			})
		}
	}
}
