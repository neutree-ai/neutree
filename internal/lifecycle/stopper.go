// Package lifecycle lets long requests and work that outlives its request end
// cleanly when the process stops, instead of being cut off at exit.
package lifecycle

import (
	"context"
	"sync"
)

// Stopper tells work that the process is stopping and waits for it to end.
type Stopper struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	stopping bool
	wg       sync.WaitGroup
}

func NewStopper() *Stopper {
	ctx, cancel := context.WithCancel(context.Background())

	return &Stopper{ctx: ctx, cancel: cancel}
}

// Context is cancelled when Stop is called.
func (s *Stopper) Context() context.Context {
	return s.ctx
}

// Add registers work that Wait waits for; the work calls done when it ends.
// ok is false once Stop has been called, and the work should not start.
func (s *Stopper) Add() (done func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopping {
		return func() {}, false
	}

	s.wg.Add(1)

	var once sync.Once

	return func() { once.Do(s.wg.Done) }, true
}

// Stop cancels Context and refuses new work.
func (s *Stopper) Stop() {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()

	s.cancel()
}

// Wait waits until every registered work has ended or ctx ends.
func (s *Stopper) Wait(ctx context.Context) error {
	done := make(chan struct{})

	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
