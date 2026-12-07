package bentoml

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const singleSafetensors = "model.safetensors"

func deep() CheckOptions { return CheckOptions{Deep: true} }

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

func writeHFSharded(t *testing.T, dir string, shards int) {
	t.Helper()

	weightMap := map[string]string{}

	for i := 1; i <= shards; i++ {
		name := fmt.Sprintf("model-%05d-of-%05d.safetensors", i, shards)
		weightMap[fmt.Sprintf("layer.%d", i)] = name
		writeFile(t, filepath.Join(dir, name), safetensorsBytes(t, 64))
	}

	index, err := json.Marshal(map[string]any{"metadata": map[string]any{}, "weight_map": weightMap})
	require.NoError(t, err)
	writeFile(t, filepath.Join(dir, safetensorsIndexName), index)
	writeFile(t, filepath.Join(dir, configFileName), []byte(`{"model_type":"qwen3"}`))
	writeFile(t, filepath.Join(dir, "tokenizer.json"), []byte(`{}`))
}

func writeHFSingle(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "model.safetensors"), safetensorsBytes(t, 32))
	writeFile(t, filepath.Join(dir, configFileName), []byte(`{"model_type":"qwen3"}`))
	writeFile(t, filepath.Join(dir, "tokenizer_config.json"), []byte(`{}`))
}
