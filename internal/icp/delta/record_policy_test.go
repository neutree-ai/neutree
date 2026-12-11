package delta

import (
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestPolicyRecordRoundTrip(t *testing.T) {
	e := state.PolicyUpsertEvent("global", state.PolicyChain{Request: []state.PolicyItem{{ID: "p", URL: "https://policy.example"}}})
	r, err := FromEvent(e)
	if err != nil {
		t.Fatal(err)
	}
	if r.Resource != "policy" || r.Op != "upsert" {
		t.Fatalf("unexpected record: %+v", r)
	}
	got, err := r.Event()
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != e.Key {
		t.Fatalf("key mismatch: %+v", got)
	}
}
