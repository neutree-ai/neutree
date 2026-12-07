package util

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCurrentNamespace(t *testing.T) {
	saFile := filepath.Join(t.TempDir(), "namespace")
	require.NoError(t, os.WriteFile(saFile, []byte("sa-ns\n"), 0o600))

	t.Setenv("POD_NAMESPACE", "pod-ns")
	require.Equal(t, "explicit", currentNamespace("explicit", saFile))
	require.Equal(t, "pod-ns", currentNamespace("", saFile))

	t.Setenv("POD_NAMESPACE", "")
	require.Equal(t, "sa-ns", currentNamespace("", saFile))
	require.Equal(t, "", currentNamespace("", filepath.Join(t.TempDir(), "missing")))
}
