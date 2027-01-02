//go:build !race

package proxy

import (
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/alloctest"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
)

// TestServeStreamAllocations has room for four allocations for each delta. One more JSON value that
// is parsed or built for each delta needs more.
func TestServeStreamAllocations(t *testing.T) {
	for _, tc := range []struct {
		upstream, client protocol.ID
		usual            float64
	}{
		{protocol.OpenAIChat, protocol.OpenAIChat, 18},
		{protocol.AnthropicMessages, protocol.AnthropicMessages, 18},
		{protocol.OpenAIResponses, protocol.OpenAIResponses, 23},
		{protocol.OpenAIChat, protocol.AnthropicMessages, 21},
	} {
		raw := benchStream(tc.upstream)
		s := benchServer(t, tc.upstream, func() io.Reader { return strings.NewReader(raw) })
		_, count := alloctest.Measure(func() { serveDiscard(s, tc.client, benchBody) })
		if count /= benchDeltas; count > tc.usual+4 {
			t.Errorf("%s to %s: %.1f allocations for each delta, usually %.0f", tc.upstream, tc.client, count, tc.usual)
		}
	}
}

type openStream struct {
	io.Reader
	idle func()
	done <-chan struct{}
}

func (s *openStream) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	if n == 0 {
		s.idle()
		<-s.done
	}
	return n, err
}

// TestOpenStreamMemory checks that a converted request holds only the body of the client while the
// answer arrives, which can take minutes. The trace record needs that body, and the answer so far
// adds about 0.2. A decoded or encoded copy of the body would add one more.
func TestOpenStreamMemory(t *testing.T) {
	const streams = 4
	log := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(log)

	text := strings.Repeat("word ", 200<<10)
	body := strings.Replace(benchBody, `"hi"`, `"`+text+`"`, 1)
	done := make(chan struct{})
	var idle, finished sync.WaitGroup
	idle.Add(streams)
	raw := benchStream(protocol.OpenAIChat)
	s := benchServer(t, protocol.OpenAIChat, func() io.Reader {
		return &openStream{strings.NewReader(raw), idle.Done, done}
	})
	before := alloctest.Live()
	for range streams {
		finished.Go(func() { serveDiscard(s, protocol.AnthropicMessages, body) })
	}
	idle.Wait()
	bodies := (alloctest.Live() - before) / streams / float64(len(body))
	close(done)
	finished.Wait()
	if bodies > 1.5 {
		t.Errorf("an open stream holds %.2f times the request body", bodies)
	}
}
