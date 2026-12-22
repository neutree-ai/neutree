package router

import (
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

type testPickContext struct{ excludeUID string }

func (c testPickContext) ExcludeUID() string { return c.excludeUID }

func TestRRPicker(t *testing.T) {
	rt := state.NewRuntime(0)
	rt.Apply(state.EndpointTargetsEvent("ep", []state.PodTarget{{UID: "a", URL: "a"}, {UID: "b", URL: "b"}}))
	v := rt.View("ep", time.Now())
	r := NewRegistry()

	first, err := r.Resolve("roundrobin").Pick(testPickContext{}, v)
	if err != nil {
		t.Fatalf("first pick failed: %v", err)
	}

	second, err := r.Resolve("rr").Pick(testPickContext{}, v)
	if err != nil || second.UID == first.UID {
		t.Fatalf("expected round-robin to alternate: first=%s second=%s err=%v", first.UID, second.UID, err)
	}

	excluded, err := r.Resolve("unknown").Pick(testPickContext{excludeUID: first.UID}, v)
	if err != nil || excluded.UID != second.UID {
		t.Fatalf("expected excluded pod %s to be skipped: got %s err=%v", first.UID, excluded.UID, err)
	}

	second.Load.CoolUntil.Store(time.Now().Add(time.Minute).UnixNano())
	if _, err := r.Resolve("rr").Pick(testPickContext{excludeUID: first.UID}, v); err != ErrNoBackend {
		t.Fatalf("expected ErrNoBackend when all pods ineligible, got %v", err)
	}

	if _, err := (Registry{}).Resolve("rr").Pick(testPickContext{}, state.RuntimeView{}); err != ErrNoBackend {
		t.Fatalf("expected ErrNoBackend on empty pods, got %v", err)
	}
}
