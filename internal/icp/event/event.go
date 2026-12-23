package event

import (
	"context"
)

type Kind string
type Event struct {
	Kind  Kind
	Key   string
	Rev   int64
	Value any
}

type Emit func(context.Context, Event) error
type Source interface {
	Name() string
	Run(context.Context, Emit) error
}
