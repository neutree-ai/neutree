package router

import (
	"errors"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

type PickContext interface {
	ExcludeUID() string
}

type EndpointPicker interface {
	Pick(PickContext, state.RuntimeView) (state.PodTarget, error)
}

type Registry map[string]EndpointPicker

func NewRegistry() Registry {
	rr := &RRPicker{}
	return Registry{"rr": rr, "roundrobin": rr}
}

func (r Registry) Resolve(logic string) EndpointPicker {
	if p := r[logic]; p != nil {
		return p
	}

	if p := r["roundrobin"]; p != nil {
		return p
	}

	return &RRPicker{}
}

var ErrNoBackend = errors.New("no available inference backend")
