package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const vectorWorkers = 8

type Record map[string]any
type UsageSink interface {
	Enqueue(Record) bool
	Drain(context.Context) error
}

type VectorSink struct {
	queue           chan Record
	done            chan struct{}
	stop            context.CancelFunc
	Dropped, Failed atomic.Uint64
}

func NewVectorSink(endpoint string, capacity int) *VectorSink {
	ctx, cancel := context.WithCancel(context.Background())
	s := &VectorSink{queue: make(chan Record, capacity), done: make(chan struct{}), stop: cancel}

	transport := &http.Transport{MaxIdleConnsPerHost: vectorWorkers}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
		transport.MaxIdleConnsPerHost = vectorWorkers
	}

	client := &http.Client{
		Timeout:       3 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	var wg sync.WaitGroup

	wg.Add(vectorWorkers)

	for range vectorWorkers {
		go func() {
			defer wg.Done()

			for {
				select {
				case <-ctx.Done():
					return
				case rec, ok := <-s.queue:
					if !ok {
						return
					}

					if err := deliverVectorRecord(ctx, client, endpoint, rec); err != nil {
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

func deliverVectorRecord(ctx context.Context, client *http.Client, endpoint string, rec Record) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 2; attempt++ {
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
	}

	return err
}

func (s *VectorSink) Enqueue(r Record) bool {
	select {
	case s.queue <- r:
		return true
	default:
		s.Dropped.Add(1)
		return false
	}
}

// Drain is called once after HTTP handlers have finished publishing.
func (s *VectorSink) Drain(ctx context.Context) error {
	close(s.queue)
	defer s.stop()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
