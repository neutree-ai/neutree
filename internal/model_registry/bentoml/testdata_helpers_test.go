package bentoml

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

// safetensorsBytes builds a valid shard holding one tensor of dataLen bytes.
func safetensorsBytes(t *testing.T, dataLen int) []byte {
	t.Helper()

	header, err := json.Marshal(map[string]any{
		"__metadata__": map[string]string{"format": "pt"},
		"w":            map[string]any{"dtype": "U8", "shape": []int{dataLen}, "data_offsets": []int{0, dataLen}},
	})
	require.NoError(t, err)

	out := make([]byte, 8, 8+len(header)+dataLen)
	binary.LittleEndian.PutUint64(out, uint64(len(header)))
	out = append(out, header...)

	return append(out, make([]byte, dataLen)...)
}

func writeHFSingle(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "model.safetensors"), safetensorsBytes(t, 32))
	writeFile(t, filepath.Join(dir, "config.json"), []byte(`{"model_type":"qwen3"}`))
	writeFile(t, filepath.Join(dir, "tokenizer_config.json"), []byte(`{}`))
}
