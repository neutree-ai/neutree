package modelmeta

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/pkg/errors"
)

// The safetensors container is specified as: 8 bytes of unsigned little-endian
// header length N, N bytes of UTF-8 JSON header mapping tensor name to
// {dtype, shape, data_offsets}, then the data. Summing prod(shape) over the
// header therefore yields the exact element count without touching the weights.
const (
	safetensorsExt          = ".safetensors"
	safetensorsHeaderLenLen = 8
	// maxSafetensorsHeaderBytes rejects a corrupt or hostile length prefix before
	// it turns into an allocation. Real headers are tens of kilobytes; a hundred
	// megabytes is orders of magnitude past any of them.
	maxSafetensorsHeaderBytes = 100 << 20
	// metadataKey is the header's one reserved, non-tensor key.
	metadataKey = "__metadata__"
)

// SafetensorsTensor is one header entry.
type SafetensorsTensor struct {
	Shape       []int64  `json:"shape"`
	DataOffsets []uint64 `json:"data_offsets"`
}

// SafetensorsHeader is a parsed shard header. Len is the JSON header length;
// Tensors leaves out __metadata__.
type SafetensorsHeader struct {
	Len     uint64
	Tensors map[string]SafetensorsTensor
}

// SafetensorsFormatError is a shard that is not a usable safetensors file, as
// opposed to one that could not be read.
type SafetensorsFormatError struct {
	// Truncated is set when the file ends before its header says it should.
	Truncated bool
	Reason    string
}

func (e *SafetensorsFormatError) Error() string { return e.Reason }

// ReadSafetensorsHeader reads the header from the start of a shard of the given
// size. Format problems are returned as *SafetensorsFormatError.
func ReadSafetensorsHeader(r io.Reader, size int64) (*SafetensorsHeader, error) {
	var lenBuf [safetensorsHeaderLenLen]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, &SafetensorsFormatError{Truncated: true, Reason: "file is shorter than the 8-byte header length"}
		}

		return nil, errors.Wrap(err, "read header length")
	}

	headerLen := binary.LittleEndian.Uint64(lenBuf[:])
	if headerLen == 0 || headerLen > maxSafetensorsHeaderBytes {
		return nil, &SafetensorsFormatError{Reason: fmt.Sprintf("header length %d is not plausible", headerLen)}
	}

	if headerLen > uint64(size-safetensorsHeaderLenLen) {
		return nil, &SafetensorsFormatError{Truncated: true, Reason: "file ends inside its header"}
	}

	raw := make([]byte, headerLen)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, errors.Wrap(err, "read header")
	}

	// __metadata__ is free-form string->string and may use keys such as "shape",
	// so it is dropped before the entries are decoded as tensors.
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, &SafetensorsFormatError{Reason: fmt.Sprintf("header is not valid JSON: %v", err)}
	}

	delete(entries, metadataKey)

	tensors := make(map[string]SafetensorsTensor, len(entries))

	for name, entry := range entries {
		var tensor SafetensorsTensor
		if err := json.Unmarshal(entry, &tensor); err != nil {
			return nil, &SafetensorsFormatError{Reason: fmt.Sprintf("tensor %q is not valid: %v", name, err)}
		}

		tensors[name] = tensor
	}

	return &SafetensorsHeader{Len: headerLen, Tensors: tensors}, nil
}

// sumSafetensorsElements returns the total element count across every
// *.safetensors shard directly under dir, or nil when there are none.
//
// Shards are enumerated by globbing rather than by reading
// model.safetensors.index.json: that index carries only a total byte size and a
// tensor-to-shard map, no shapes, so it cannot produce a count. Deriving a count
// from the byte size would mean assuming a dtype, which is an estimate.
func sumSafetensorsElements(dir string) (*int64, error) {
	shards, err := filepath.Glob(filepath.Join(dir, "*"+safetensorsExt))
	if err != nil {
		return nil, err
	}

	if len(shards) == 0 {
		return nil, nil
	}

	var total int64

	for _, shard := range shards {
		count, err := countShardElements(shard)
		if err != nil {
			return nil, errors.Wrapf(err, "read safetensors header of %s", filepath.Base(shard))
		}

		if count > math.MaxInt64-total {
			return nil, errors.Errorf("element count of %s overflows", filepath.Base(shard))
		}

		total += count
	}

	return &total, nil
}

func countShardElements(path string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return 0, err
	}

	header, err := ReadSafetensorsHeader(file, stat.Size())
	if err != nil {
		return 0, err
	}

	var total int64

	for name, tensor := range header.Tensors {
		elements, err := elementCount(tensor.Shape)
		if err != nil {
			return 0, errors.Wrapf(err, "tensor %q", name)
		}

		if elements > math.MaxInt64-total {
			return 0, errors.New("element count overflows")
		}

		total += elements
	}

	return total, nil
}

// elementCount is prod(shape). An empty shape is a scalar, so the product starts
// at one.
func elementCount(shape []int64) (int64, error) {
	count := int64(1)

	for _, dim := range shape {
		if dim < 0 {
			return 0, errors.Errorf("negative dimension %d", dim)
		}

		if dim != 0 && count > math.MaxInt64/dim {
			return 0, errors.New("shape product overflows")
		}

		count *= dim
	}

	return count, nil
}
