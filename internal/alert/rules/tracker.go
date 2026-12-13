package rules

import "sort"

type verdict int

const (
	verdictNone verdict = iota
	// verdictFire reports (or refreshes) the firing alert.
	verdictFire
	// verdictResolve reports the alert resolved.
	verdictResolve
)

// probeTracker turns probe results into alert verdicts: threshold consecutive
// failures fire, and keep firing on every further failure; a success resolves.
type probeTracker struct {
	threshold int
	states    map[string]*probeState
}

type probeState struct {
	failures int
	firing   bool
	lastErr  string
}

func newProbeTracker(threshold int) *probeTracker {
	return &probeTracker{threshold: threshold, states: map[string]*probeState{}}
}

// observe records one probe of key; errMsg is empty on success.
func (t *probeTracker) observe(key, errMsg string) verdict {
	s, known := t.states[key]
	if !known {
		s = &probeState{}
		t.states[key] = s
	}

	if errMsg == "" {
		wasFiring := s.firing
		*s = probeState{}

		// An unknown key may have an alert open from before this process
		// (another leader); resolving a closed one is a no-op.
		if wasFiring || !known {
			return verdictResolve
		}

		return verdictNone
	}

	s.failures++
	s.lastErr = errMsg

	if s.failures >= t.threshold {
		s.firing = true
		return verdictFire
	}

	return verdictNone
}

// retain forgets every key not in keep.
func (t *probeTracker) retain(keep map[string]*probeTarget) {
	for key := range t.states {
		if _, ok := keep[key]; !ok {
			delete(t.states, key)
		}
	}
}

func (t *probeTracker) firingKeys() []string {
	var keys []string

	for key, s := range t.states {
		if s.firing {
			keys = append(keys, key)
		}
	}

	sort.Strings(keys)

	return keys
}

func (t *probeTracker) lastError(key string) string {
	if s, ok := t.states[key]; ok {
		return s.lastErr
	}

	return ""
}
