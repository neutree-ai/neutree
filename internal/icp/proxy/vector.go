package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultVectorWorkers       = 8
	defaultVectorTimeout       = 3 * time.Second
	defaultVectorQueueMaxBytes = 64 << 20
	defaultVectorRetryWindow   = 60 * time.Second
	vectorInitialBackoff       = 100 * time.Millisecond
	vectorMaxBackoff           = 2 * time.Second
)

type vectorItem struct {
	record Record
	bytes  int64
}

type VectorSink struct {
	queue           chan vectorItem
	done            chan struct{}
	stop            context.CancelFunc
	maxBytes        int64
	queuedBytes     atomic.Int64
	Dropped, Failed atomic.Uint64
	Trimmed         atomic.Uint64
}

func NewVectorSink(endpoint string, capacity int, maxBytes int64, workers int, timeout time.Duration) *VectorSink {
	if maxBytes <= 0 {
		maxBytes = defaultVectorQueueMaxBytes
	}

	if workers <= 0 {
		workers = defaultVectorWorkers
	}

	if timeout <= 0 {
		timeout = defaultVectorTimeout
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &VectorSink{
		queue:    make(chan vectorItem, capacity),
		done:     make(chan struct{}),
		stop:     cancel,
		maxBytes: maxBytes,
	}

	transport := &http.Transport{MaxIdleConnsPerHost: workers}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
		transport.MaxIdleConnsPerHost = workers
	}

	client := &http.Client{
		Timeout:       timeout,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	var wg sync.WaitGroup

	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			for {
				if ctx.Err() != nil {
					return
				}

				select {
				case <-ctx.Done():
					return
				case item, ok := <-s.queue:
					if !ok {
						return
					}

					if ctx.Err() != nil {
						s.queuedBytes.Add(-item.bytes)
						return
					}

					err := deliverVectorRecord(ctx, client, endpoint, item.record)
					s.queuedBytes.Add(-item.bytes)

					if err != nil {
						s.Failed.Add(1)
						slog.Warn("Vector delivery failed", "error", err)
					}
				}
			}
		}()
	}

	go func() {
		wg.Wait()
		transport.CloseIdleConnections()
		close(s.done)
	}()

	return s
}

func (s *VectorSink) QueuedBytes() int64 { return s.queuedBytes.Load() }

func (s *VectorSink) reserveBytes(n int64) bool {
	if n <= 0 || s.maxBytes <= 0 {
		return true
	}

	for {
		cur := s.queuedBytes.Load()
		if cur+n > s.maxBytes {
			return false
		}

		if s.queuedBytes.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func traceBodyBytes(r Record) int64 {
	ai, _ := r["ai"].(Record)
	trace, _ := ai["trace"].(Record)

	if trace == nil {
		return 0
	}

	req, _ := trace["request_body"].(string)
	resp, _ := trace["response_body"].(string)

	return int64(len(req) + len(resp))
}

func withoutTraceBodies(r Record) Record {
	ai, _ := r["ai"].(Record)
	trace, _ := ai["trace"].(Record)

	if trace == nil {
		return r
	}

	clonedTrace := maps.Clone(trace)
	delete(clonedTrace, "request_body")
	delete(clonedTrace, "response_body")

	clonedAI := maps.Clone(ai)
	clonedAI["trace"] = clonedTrace

	cloned := maps.Clone(r)
	cloned["ai"] = clonedAI

	return cloned
}

func deliverVectorRecord(ctx context.Context, client *http.Client, endpoint string, rec Record) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	deadline := time.Now().Add(defaultVectorRetryWindow)
	backoff := vectorInitialBackoff

	for {
		var req *http.Request

		req, err = http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
		if err != nil {
			return err
		}

		req.Header.Set("Content-Type", "application/json")

		var resp *http.Response

		resp, err = client.Do(req)
		if err == nil {
			// Drain for connection reuse; delivery is acknowledged by the HTTP status.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()

			if resp.StatusCode/100 == 2 {
				return nil
			}

			err = fmt.Errorf("Vector returned %s", resp.Status)

			if resp.StatusCode < 500 {
				return err
			}
		}

		remaining := time.Until(deadline)
		if remaining <= 0 || ctx.Err() != nil {
			return err
		}

		wait := min(backoff, remaining)
		timer := time.NewTimer(wait)

		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}

		backoff = min(backoff*2, vectorMaxBackoff)
	}
}

func (s *VectorSink) Enqueue(r Record) bool {
	bodyBytes := traceBodyBytes(r)
	reserved := int64(0)

	if bodyBytes > 0 {
		if s.reserveBytes(bodyBytes) {
			reserved = bodyBytes
		} else {
			r = withoutTraceBodies(r)

			s.Trimmed.Add(1)
		}
	}

	select {
	case s.queue <- vectorItem{record: r, bytes: reserved}:
		return true
	default:
		if reserved > 0 {
			s.queuedBytes.Add(-reserved)
		}

		s.Dropped.Add(1)

		return false
	}
}

// Drain is called once after HTTP handlers have finished publishing.
func (s *VectorSink) Drain(ctx context.Context) error {
	close(s.queue)

	select {
	case <-s.done:
		s.stop()
		return nil
	case <-ctx.Done():
		s.stop()
		<-s.done

		for item := range s.queue {
			s.queuedBytes.Add(-item.bytes)
		}

		return ctx.Err()
	}
}
