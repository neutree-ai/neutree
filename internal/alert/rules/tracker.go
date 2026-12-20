package rules

import (
	"iter"
	"maps"
	"slices"
	"time"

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
// fire, and keep firing on every further failure; a success resolves.
type probeTracker struct {
	threshold int
	// alertOf renders a state's alert; a state without failures renders the resolved one.
	alertOf func(s *probeState) alert.PostableAlert
	states  map[string]*probeState
}

type probeState struct {
	endpointRef
	failures int
	firing   bool
	lastErr  string
}

func newProbeTracker(threshold int, alertOf func(s *probeState) alert.PostableAlert) *probeTracker {
	return &probeTracker{threshold: threshold, alertOf: alertOf, states: map[string]*probeState{}}
}

// observe records one probe of ref, errMsg empty on success, and returns the
// alert to report, if any.
func (t *probeTracker) observe(ref endpointRef, errMsg string, now time.Time) *alert.PostableAlert {
	s, known := t.states[ref.key()]
	if !known {
		s = &probeState{endpointRef: ref}
		t.states[ref.key()] = s
	}

	if errMsg == "" {
		wasFiring := s.firing
		*s = probeState{endpointRef: ref}

		// An unknown key may have an alert open from before this process
		// (another leader); resolving a closed one is a no-op.
		if !wasFiring && known {
			return nil
		}

		a := t.alertOf(s)
		a.EndsAt = now

		return &a
	}

	s.failures++
	s.lastErr = errMsg

	if s.failures < t.threshold {
		return nil
	}

	s.firing = true
	a := t.alertOf(s)

	return &a
}

func (t *probeTracker) isFiring(ref endpointRef) bool {
	s, ok := t.states[ref.key()]
	return ok && s.firing
}

// refreshFiring returns the firing alerts of every key not in probed, in key order.
func (t *probeTracker) refreshFiring(probed map[string]string) []alert.PostableAlert {
	var alerts []alert.PostableAlert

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
