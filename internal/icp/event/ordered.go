package event

import "context"

// Ordered delivers events to a single consumer in FIFO order.
type Ordered struct{ pending chan Event }

func NewOrdered(capacity int) *Ordered {
	return &Ordered{pending: make(chan Event, capacity)}
}

func (q *Ordered) Emit(ctx context.Context, e Event) error {
	select {
	case q.pending <- e:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (q *Ordered) Run(ctx context.Context, apply func(Event)) {
	for ctx.Err() == nil {
		select {
		case e := <-q.pending:
			apply(e)
		case <-ctx.Done():
			return
		}
	}
}
