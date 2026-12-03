package bentoml

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var creationTimeLine = regexp.MustCompile(`(?m)^creation_time: .*$`)

func packedModelYAML(t *testing.T, srcDir string) string {
	t.Helper()

	archivePath, err := CreateArchiveWithProgress(srcDir, "Demo-Model", "V1", nil)
	require.NoError(t, err)

	defer os.Remove(archivePath)

	f, err := os.Open(archivePath)
	require.NoError(t, err)

	defer f.Close()

	dest := t.TempDir()
	require.NoError(t, untarGzFromReader(f, dest, nil))

	data, err := os.ReadFile(filepath.Join(dest, ModelYAMLFileName))
	require.NoError(t, err)

	return creationTimeLine.ReplaceAllString(string(data), "creation_time: <now>")
}

// The expected text was captured from CreateArchiveWithProgress before the
// model.yaml logic moved into a shared helper; CLI packing must not drift.
func TestCreateArchiveModelYAMLUnchanged(t *testing.T) {
	t.Run("generated", func(t *testing.T) {
		src := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(src, "weights.bin"), make([]byte, 2000), 0o644))

		assert.Equal(t, `name: Demo-Model
version: V1
module: ""
size: 2kB
api_version: v1
signatures: {}
labels: {}
options: {}
metadata: {}
context:
    framework_name: transformers
    framework_versions: {}
    bentoml_version: 1.4.6
    python_version: "3.12"
creation_time: <now>
`, packedModelYAML(t, src))
	})

	t.Run("existing is refreshed", func(t *testing.T) {
		src := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(src, "weights.bin"), make([]byte, 2000), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(src, ModelYAMLFileName),
			[]byte("name: old\nversion: old\nmodule: transformers\nlabels:\n  team: a\ncreation_time: \"2020\"\n"), 0o644))

		assert.Equal(t, `name: Demo-Model
version: V1
module: transformers
size: 2.084kB
api_version: ""
signatures: {}
labels:
    team: a
options: {}
metadata: {}
context:
    framework_name: ""
    framework_versions: {}
    bentoml_version: ""
    python_version: ""
creation_time: <now>
`, packedModelYAML(t, src))
	})

	t.Run("unparseable is kept verbatim", func(t *testing.T) {
		src := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(src, ModelYAMLFileName), []byte("name: [unclosed"), 0o644))

		assert.Equal(t, "name: [unclosed", packedModelYAML(t, src))
	})
}
