package modelmeta

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// __metadata__ is free-form string->string; keys that collide with tensor
// fields must not make a valid header undecodable.
func TestReadSafetensorsHeader_MetadataKeysDoNotCollideWithTensorFields(t *testing.T) {
	header := map[string]any{
		"__metadata__": map[string]string{"format": "pt", "shape": "custom", "dtype": "x", "data_offsets": "y"},
		"w":            map[string]any{"dtype": "F16", "shape": []int64{2, 2}, "data_offsets": []int64{0, 8}},
	}

	raw, err := json.Marshal(header)
	require.NoError(t, err)

	buf := new(bytes.Buffer)
	buf.Write(u64le(uint64(len(raw))))
	buf.Write(raw)
	buf.Write(make([]byte, 8))

	got, err := ReadSafetensorsHeader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)

	assert.Equal(t, uint64(len(raw)), got.Len)
	assert.Equal(t, map[string]SafetensorsTensor{"w": {Shape: []int64{2, 2}, DataOffsets: []uint64{0, 8}}}, got.Tensors)
}
