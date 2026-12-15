package event

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLatestDelivery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	q := NewLatest(2)
	for _, e := range []Event{
		{Kind: "a", Key: "old"}, {Kind: "a", Key: "shared", Value: 1},
		{Kind: "a", Key: "shared", Value: 2}, {Kind: "a", Key: "new"},
		{Kind: "b", Key: "shared"},
	} {
		require.NoError(t, q.Emit(ctx, e))
	}
	var got []Event
	q.Run(ctx, func(e Event) {
		got = append(got, e)
		if len(got) == 3 {
			cancel()
		}
	})
	require.Equal(t, []Event{{Kind: "a", Key: "shared", Value: 2}, {Kind: "b", Key: "shared"}, {Kind: "a", Key: "new"}}, got)
}

func TestOrderedDelivery(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	q := NewOrdered(2)
	require.NoError(t, q.Emit(ctx, Event{Rev: 1}))
	require.NoError(t, q.Emit(ctx, Event{Rev: 2}))

	full, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- q.Emit(full, Event{Rev: 3}) }()
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("blocked emit did not return")
	}

	var got []int64
	q.Run(ctx, func(e Event) {
		got = append(got, e.Rev)
		if len(got) == 2 {
			stop()
		}
	})
	require.Equal(t, []int64{1, 2}, got)
}
