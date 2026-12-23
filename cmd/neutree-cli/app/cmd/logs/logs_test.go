package logs

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/cmd/neutree-cli/app/cmd/global"
)

func TestJobLogsCmd(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/jobs/team-a/hello/logs", r.URL.Path)
		assert.Equal(t, "5", r.URL.Query().Get("tail_lines"))
		_, _ = w.Write([]byte("line 1\nline 2\n"))
	}))
	defer server.Close()

	global.ServerURL, global.APIKey = server.URL, "sk_test"
	t.Cleanup(func() { global.ServerURL, global.APIKey = "", "" })

	var out bytes.Buffer

	cmd := NewLogsCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"job", "hello", "-w", "team-a", "--tail", "5"})

	require.NoError(t, cmd.Execute())
	assert.Equal(t, "line 1\nline 2\n", out.String())
}

func TestJobLogsCmdServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"job has not been submitted to the cluster yet, so it has no logs"}`))
	}))
	defer server.Close()

	global.ServerURL, global.APIKey = server.URL, "sk_test"
	t.Cleanup(func() { global.ServerURL, global.APIKey = "", "" })

	cmd := NewLogsCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"job", "hello"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not been submitted")
}

func TestJobLogsCmdRejectsNegativeTail(t *testing.T) {
	cmd := NewLogsCmd()
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"job", "hello", "--tail", "-1"})

	require.ErrorContains(t, cmd.Execute(), "--tail")
}
