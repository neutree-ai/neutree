package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

const MaxFrame = 4 << 20
const MaxStream = 16 << 20

type Frame struct {
	Raw      []byte
	Name, ID string
	Data     []byte
	HasData  bool
	// GeneratedBytes counts only the generated delta carried by this output frame.
	GeneratedBytes int
}

// Failed recognizes a wire error before committing a retryable upstream attempt.
func (f Frame) Failed() bool {
	if f.Name == streamError || f.Name == responseFailed {
		return true
	}
	var body struct {
		Type  string
		Error json.RawMessage
	}

	return json.Unmarshal(f.Data, &body) == nil && (body.Type == streamError || body.Type == responseFailed || hasValue(body.Error))
}

// FrameReader owns the read-ahead buffer. After Next, Reader starts immediately
// after that frame, including bytes already read from the underlying connection.
type FrameReader struct {
	*bufio.Reader
	first bool
	id    string
	size  int
}

func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{Reader: bufio.NewReaderSize(r, 32<<10), first: true}
}

// ParseFrame reads a complete native hook frame already held in memory.
func ParseFrame(raw []byte) (Frame, error) {
	reader := FrameReader{Reader: bufio.NewReaderSize(bytes.NewReader(raw), min(len(raw), 4096)), first: true}
	return reader.Next()
}

// Next returns an owned frame, safe to retain across reads and hook callbacks.
func (r *FrameReader) Next() (Frame, error) {
	f := Frame{ID: r.id}
	start := 0

	for {
		c, err := r.ReadByte()
		if err != nil {
			if err == io.EOF && len(f.Raw) > 0 {
				err = io.ErrUnexpectedEOF
			}

			return Frame{}, err
		}

		f.Raw = append(f.Raw, c)
		end := len(f.Raw) - 1

		if c == '\r' {
			if next, _ := r.Peek(1); len(next) > 0 && next[0] == '\n' {
				_, _ = r.Discard(1)

				f.Raw = append(f.Raw, '\n')
			}
		}

		if r.size+len(f.Raw) > MaxStream {
			return Frame{}, errors.New("SSE stream exceeds 16 MiB")
		}

		if len(f.Raw) > MaxFrame {
			return Frame{}, errors.New("SSE frame exceeds 4 MiB")
		}

		if c != '\n' && c != '\r' {
			continue
		}

		line := f.Raw[start:end]
		start = len(f.Raw)

		if r.first {
			line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
			r.first = false
		}

		if len(line) == 0 {
			r.size += len(f.Raw)
			return f, nil
		}

		key, val, _ := bytes.Cut(line, []byte(":"))
		val = bytes.TrimPrefix(val, []byte(" "))

		switch string(key) {
		case "event":
			f.Name = string(val)
		case "id":
			if bytes.IndexByte(val, 0) < 0 {
				r.id = string(val)
				f.ID = r.id
			}
		case "data":
			if f.HasData {
				f.Data = append(f.Data, '\n')
			}

			f.HasData = true
			f.Data = append(f.Data, val...)
		}
	}
}

func ScanSSE(r io.Reader, emit func(Frame) error) error {
	reader := NewFrameReader(r)

	for {
		f, err := reader.Next()
		if err == io.EOF {
			return nil
		}

		if err != nil {
			return err
		}

		if err = emit(f); err != nil {
			return err
		}
	}
}
