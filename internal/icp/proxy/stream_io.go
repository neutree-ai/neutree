package proxy

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
)

type streamHeartbeat struct {
	interval   time.Duration
	nextFlush  func() time.Time
	timer      *time.Timer
	tick       <-chan time.Time
	flushTimer *time.Timer
	flushTick  <-chan time.Time
	onFlush    func() error
	onWriteErr func(error)
}

func (h *streamHeartbeat) reset() {
	if h.interval == 0 {
		return
	}

	if h.timer == nil {
		h.timer = time.NewTimer(h.interval)
		h.tick = h.timer.C
	} else {
		h.timer.Reset(h.interval)
	}
}

func (h *streamHeartbeat) resetFlush() {
	if h.nextFlush == nil {
		return
	}

	deadline := h.nextFlush()
	if deadline.IsZero() {
		if h.flushTimer != nil {
			h.flushTimer.Stop()
		}

		h.flushTick = nil

		return
	}

	delay := time.Until(deadline)
	if h.flushTimer == nil {
		h.flushTimer = time.NewTimer(delay)
	} else {
		h.flushTimer.Reset(delay)
	}

	h.flushTick = h.flushTimer.C
}
func (h *streamHeartbeat) stop() {
	h.interval = 0
	h.nextFlush = nil
	h.onFlush = nil

	if h.timer != nil {
		h.timer.Stop()
		h.tick = nil
	}

	if h.flushTimer != nil {
		h.flushTimer.Stop()
		h.flushTick = nil
	}
}

// Only the handler writes or touches stream state. Next returns owned bytes.
func (h *streamHeartbeat) scan(w http.ResponseWriter, reader *protocol.FrameReader, cancel context.CancelCauseFunc,
	consume func(protocol.Frame) error,
) (exitErr error) {
	if h.interval == 0 && h.nextFlush == nil {
		for {
			f, err := reader.Next()
			if err != nil {
				return err
			}

			if err = consume(f); err != nil {
				return err
			}
		}
	}
	type result struct {
		frame protocol.Frame
		err   error
	}
	frames := make(chan result)
	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			f, err := reader.Next()
			select {
			case frames <- result{f, err}:
			case <-stop:
				return
			}

			if err != nil {
				return
			}
		}
	}()

	readerFinished := false
	defer func() {
		close(stop)

		if !readerFinished {
			cancel(exitErr)
		}

		<-done
	}()

	for {
		select {
		case r := <-frames:
			if r.err != nil {
				readerFinished = true
				return r.err
			}

			if err := consume(r.frame); err != nil {
				return err
			}

			h.resetFlush()
		case <-h.tick:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				if h.onWriteErr != nil {
					h.onWriteErr(err)
				}

				return err
			}

			if err := http.NewResponseController(w).Flush(); err != nil {
				if h.onWriteErr != nil {
					h.onWriteErr(err)
				}

				return err
			}

			h.reset()
		case <-h.flushTick:
			if h.onFlush != nil {
				if err := h.onFlush(); err != nil {
					return err
				}
			}

			h.resetFlush()
		}
	}
}
