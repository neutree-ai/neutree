package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStopper(t *testing.T) {
	s := NewStopper()

	done, ok := s.Add()
	require.True(t, ok)

	ended := make(chan struct{})

	go func() {
		<-s.Context().Done()
		close(ended)
		done()
		done() // a second call is harmless
	}()

	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, s.Wait(short), context.DeadlineExceeded, "the work has not been told to stop")

	s.Stop()

	_, ok = s.Add()
	assert.False(t, ok, "no new work once stopping")

	require.NoError(t, s.Wait(context.Background()))
	<-ended
}
