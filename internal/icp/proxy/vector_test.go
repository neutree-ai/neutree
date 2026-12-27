package proxy

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestVectorRecoversAfterOutage(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	sink := NewVectorSink("http://"+addr, 256, 0, 4, time.Second)
	for i := range 100 {
		require.True(t, sink.Enqueue(Record{"seq": i}))
	}

	time.Sleep(time.Second)

	var delivered atomic.Int32
	ln2, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered.Add(1)
		w.WriteHeader(http.StatusOK)
	})}
	defer srv.Close()
	go func() { _ = srv.Serve(ln2) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, sink.Drain(ctx))
	require.Equal(t, int32(100), delivered.Load())
	require.Equal(t, uint64(0), sink.Failed.Load())
	require.Equal(t, uint64(0), sink.Dropped.Load())
}

func TestVectorDoesNotRetry4xx(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	sink := NewVectorSink(srv.URL, 16, 0, 1, time.Second)
	require.True(t, sink.Enqueue(Record{"id": "bad"}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, sink.Drain(ctx))
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, uint64(1), sink.Failed.Load())
}

func TestVectorDrainDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	sink := NewVectorSink("http://"+addr, 32, 0, 4, time.Second)
	for i := range 10 {
		require.True(t, sink.Enqueue(Record{"seq": i}))
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err = sink.Drain(ctx)
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, elapsed, 400*time.Millisecond)
	select {
	case <-sink.done:
	default:
		t.Fatal("workers left running after Drain returned")
	}
	require.Equal(t, int64(0), sink.QueuedBytes())
}

func TestVectorQueueByteLimit(t *testing.T) {
	unblock := make(chan struct{})
	var mu sync.Mutex
	var delivered []Record

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-unblock
		var rec Record
		require.NoError(t, json.NewDecoder(r.Body).Decode(&rec))
		mu.Lock()
		delivered = append(delivered, rec)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	const limit int64 = 2048
	sink := NewVectorSink(srv.URL, 32, limit, 2, 5*time.Second)

	makeRec := func(id string) Record {
		return Record{
			"id": id,
			"ai": Record{
				"trace": Record{
					"request_model": "m",
					"request_body":  strings.Repeat("q", 800),
					"response_body": strings.Repeat("a", 800),
				},
				"statistics": Record{
					"usage": Record{"total_tokens": 42},
				},
			},
		}
	}

	for i := range 6 {
		require.True(t, sink.Enqueue(makeRec(string(rune('0'+i)))))
		require.LessOrEqual(t, sink.QueuedBytes(), limit)
	}
	require.Greater(t, sink.Trimmed.Load(), uint64(0))

	close(unblock)

	require.Eventually(t, func() bool {
		mu.Lock()
		n := len(delivered)
		mu.Unlock()
		return n == 6 && sink.QueuedBytes() == 0
	}, 3*time.Second, 10*time.Millisecond)

	mu.Lock()
	firstBatch := append([]Record(nil), delivered...)
	mu.Unlock()

	withBodies := 0
	withoutBodies := 0
	for _, rec := range firstBatch {
		ai := rec["ai"].(map[string]any)
		stats, ok := ai["statistics"].(map[string]any)
		require.True(t, ok, "statistics must be preserved")
		require.Equal(t, float64(42), stats["usage"].(map[string]any)["total_tokens"])

		trace := ai["trace"].(map[string]any)
		_, hasReq := trace["request_body"]
		_, hasResp := trace["response_body"]
		if hasReq || hasResp {
			require.True(t, hasReq && hasResp)
			withBodies++
		} else {
			withoutBodies++
		}
	}
	require.Equal(t, 1, withBodies)
	require.Equal(t, 5, withoutBodies)

	require.True(t, sink.Enqueue(makeRec("fresh")))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, sink.Drain(ctx))
	require.Equal(t, int64(0), sink.QueuedBytes())

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, delivered, 7)
	lastTrace := delivered[6]["ai"].(map[string]any)["trace"].(map[string]any)
	require.Equal(t, strings.Repeat("q", 800), lastTrace["request_body"])
	require.Equal(t, strings.Repeat("a", 800), lastTrace["response_body"])
}
