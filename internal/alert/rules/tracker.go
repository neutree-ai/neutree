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
// fire, and keep firing on every further failure. Every success resolves:
// resolving a closed alert is a no-op, and an alert may be open from another
// leader or because an earlier resolve was not recorded.
type probeTracker struct {
	threshold int
	// minDown, when set, also requires the failures to span this long before
	// they fire.
	minDown time.Duration
	now     func() time.Time
	// alertOf renders a state's alert; a state without failures renders the resolved one.
	alertOf func(s *probeState) alert.Alert
	states  map[string]*probeState
}

type probeState struct {
	endpointRef
	failures int
	// since is when the first of the failures was seen.
	since   time.Time
	firing  bool
	lastErr string
	// refusals counts the rounds in a row the gateway refused the probe.
	refusals int
	// warnedAt is when a refusal was last logged.
	warnedAt time.Time
}

func newProbeTracker(threshold int, now func() time.Time, alertOf func(s *probeState) alert.Alert) *probeTracker {
	return &probeTracker{threshold: threshold, now: now, alertOf: alertOf, states: map[string]*probeState{}}
}

func (t *probeTracker) state(ref endpointRef) *probeState {
	s, ok := t.states[ref.key()]
	if !ok {
		s = &probeState{endpointRef: ref}
		t.states[ref.key()] = s
	}

	return s
}

// observe records one probe of ref, errMsg empty on success, and returns the
// alert to report, if any.
func (t *probeTracker) observe(ref endpointRef, errMsg string) *alert.Alert {
	s := t.state(ref)

	if errMsg == "" {
		*s = probeState{endpointRef: ref}

		a := t.alertOf(s)
		a.Resolved = true

		return &a
	}

	if s.failures == 0 {
		s.since = t.now()
	}

	s.failures++
	s.lastErr = errMsg
	s.refusals = 0
	s.warnedAt = time.Time{}

	if s.failures < t.threshold || (!s.firing && t.now().Sub(s.since) < t.minDown) {
		return nil
	}

	s.firing = true
	a := t.alertOf(s)

	return &a
}

// refused records a round in which ref's probe was refused; its count and
// firing state stay as they are.
func (t *probeTracker) refused(ref endpointRef) {
	t.state(ref).refusals++
}

// warnRefused reports whether a refusal of ref is to be logged now: the first
// one, then at most once every refusalLogInterval.
func (t *probeTracker) warnRefused(ref endpointRef) bool {
	s := t.state(ref)

	if now := t.now(); s.warnedAt.IsZero() || now.Sub(s.warnedAt) >= refusalLogInterval {
		s.warnedAt = now
		return true
	}

	return false
}

func (t *probeTracker) isFiring(ref endpointRef) bool {
	s, ok := t.states[ref.key()]
	return ok && s.firing
}

// refreshFiring returns the firing alerts of every key not in probed, in key
// order. A refusal says nothing new about a firing alert, so it stays refreshed
// for threshold refused rounds; after that it is left to go stale, since its
// state is then unknown.
func (t *probeTracker) refreshFiring(probed map[string]string) []alert.Alert {
	var alerts []alert.Alert

	for _, key := range slices.Sorted(maps.Keys(t.states)) {
		s := t.states[key]
		if _, ok := probed[key]; ok || !s.firing || s.refusals > t.threshold {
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
