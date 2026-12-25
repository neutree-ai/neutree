package protocol

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestSSEWireBoundaries(t *testing.T) {
	wire := "\ufeff:heartbeat\r\n\r\nevent: x\rdata: one\ndata: two\r\n\r"
	var got bytes.Buffer
	var data []string
	err := ScanSSE(iotest.OneByteReader(strings.NewReader(wire)), func(f Frame) error {
		got.Write(f.Raw)
		if f.HasData {
			data = append(data, f.Name+"="+string(f.Data))
		}
		return nil
	})
	if err != nil || got.String() != wire || strings.Join(data, "") != "x=one\ntwo" {
		t.Fatal(data, got.String(), err)
	}
	count := 0
	err = ScanSSE(strings.NewReader("data: complete\n\ndata: partial"), func(Frame) error { count++; return nil })
	if err != io.ErrUnexpectedEOF || count != 1 {
		t.Fatal(count, err)
	}
}

func TestSSELongStream(t *testing.T) {
	chunk := []byte("data: " + strings.Repeat("x", 242) + "\n\n")
	count := (32<<20)/len(chunk) + 1
	seen := 0
	err := ScanSSE(bytes.NewReader(bytes.Repeat(chunk, count)), func(f Frame) error {
		if !f.HasData {
			t.Fatal("missing frame data")
		}
		seen++
		return nil
	})
	if err != nil || seen != count {
		t.Fatalf("seen=%d want=%d err=%v", seen, count, err)
	}
}

func TestSSELimits(t *testing.T) {
	one := strings.Repeat("x", MaxFrame-2) + "\n\n"
	err := ScanSSE(strings.NewReader("x"+one), func(Frame) error { t.Fatal("oversize frame delivered"); return nil })
	if err == nil || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatal(err)
	}
}

func TestWhitespaceNullIsEmpty(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, []byte(" null "), []byte("\nnull\t")} {
		if !isNull(raw) {
			t.Fatalf("raw %q is not null", raw)
		}
	}
	if (Frame{HasData: true, Data: []byte("{\"error\": \n null}")}).Failed() {
		t.Fatal("whitespace null error was treated as a failure")
	}
}
