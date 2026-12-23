package rules

import (
	"iter"
	"maps"
	"slices"

	"github.com/neutree-ai/neutree/internal/alert"
)

// endpointRef names a probed endpoint; the gateway check uses the zero value.
type endpointRef struct {
	workspace string
	name      string
}

func (r endpointRef) key() string {
	return r.workspace + "/" + r.name
}

// probeTracker turns probe results into alerts: threshold consecutive failures
// fire, and keep firing on every further failure; a success resolves. The
// first success of a key also resolves, since an alert may be open from before
// this tracker (another leader).
type probeTracker struct {
	threshold int
	// alertOf renders a state's alert; a state without failures renders the resolved one.
	alertOf func(s *probeState) alert.Alert
	states  map[string]*probeState
}

type probeState struct {
	endpointRef
	failures int
	firing   bool
	lastErr  string
	// resolveSent is set once a success has been reported.
	resolveSent bool
	// refused is set while the gateway refuses the probe.
	refused bool
}

func newProbeTracker(threshold int, alertOf func(s *probeState) alert.Alert) *probeTracker {
	return &probeTracker{threshold: threshold, alertOf: alertOf, states: map[string]*probeState{}}
}

// observe records one probe of ref, errMsg empty on success, and returns the
// alert to report, if any.
func (t *probeTracker) observe(ref endpointRef, errMsg string) *alert.Alert {
	s, ok := t.states[ref.key()]
	if !ok {
		s = &probeState{endpointRef: ref}
		t.states[ref.key()] = s
	}

	if errMsg == "" {
		wasFiring, resolveSent := s.firing, s.resolveSent
		*s = probeState{endpointRef: ref, resolveSent: true}

		// Resolving a closed alert is a no-op.
		if !wasFiring && resolveSent {
			return nil
		}

		a := t.alertOf(s)
		a.Resolved = true

		return &a
	}

	s.failures++
	s.lastErr = errMsg
	s.refused = false

	if s.failures < t.threshold {
		return nil
	}

	s.firing = true
	a := t.alertOf(s)

	return &a
}

// markRefused records that ref's probe was refused and reports whether it
// was not already; its count and firing state stay as they are.
func (t *probeTracker) markRefused(ref endpointRef) bool {
	s, ok := t.states[ref.key()]
	if !ok {
		s = &probeState{endpointRef: ref}
		t.states[ref.key()] = s
	}

	first := !s.refused
	s.refused = true

	return first
}

func (t *probeTracker) isFiring(ref endpointRef) bool {
	s, ok := t.states[ref.key()]
	return ok && s.firing
}

// refreshFiring returns the firing alerts of every key not in probed, in key order.
func (t *probeTracker) refreshFiring(probed map[string]string) []alert.Alert {
	var alerts []alert.Alert

	for _, key := range slices.Sorted(maps.Keys(t.states)) {
		if _, ok := probed[key]; ok || !t.states[key].firing {
			continue
		}

		alerts = append(alerts, t.alertOf(t.states[key]))
	}

	return alerts
}

// retain forgets every key not in keep.
func (t *probeTracker) retain(keep iter.Seq[string]) {
	kept := make(map[string]*probeState)

	for key := range keep {
		if s, ok := t.states[key]; ok {
			kept[key] = s
		}
	}

	t.states = kept
}
