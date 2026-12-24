package rules

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/alert"
)

// scriptedGateway answers the probes of each endpoint from a script of
// statuses, the last one repeating; the gateway root answers rootStatus.
type scriptedGateway struct {
	mu         sync.Mutex
	rootStatus int
	script     map[string][]int
	probes     map[string]int
	rootChecks int
}

func (g *scriptedGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if r.URL.Path == "/" {
		g.rootChecks++

		w.WriteHeader(g.rootStatus)

		return
	}

	name := strings.Split(r.URL.Path, "/")[4]
	steps := g.script[name]
	i := min(g.probes[name], len(steps)-1)
	g.probes[name]++

	w.WriteHeader(steps[i])
}

func (g *scriptedGateway) count(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.probes[name]
}

// timedAlert is a reported alert and the fake time it was reported at.
type timedAlert struct {
	alert.Alert
	at time.Time
}

// recheckRound runs one round on a fake clock in the background.
type recheckRound struct {
	clock   *clocktesting.FakeClock
	mu      sync.Mutex
	alerts  []timedAlert
	done    chan struct{}
	cancel  context.CancelFunc
	started time.Time
}

func startRound(t *testing.T, rule *EndpointUnavailable, clock *clocktesting.FakeClock) *recheckRound {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	rr := &recheckRound{clock: clock, done: make(chan struct{}), cancel: cancel, started: clock.Now()}
	t.Cleanup(cancel)

	go func() {
		defer close(rr.done)

		_ = rule.Evaluate(ctx, func(alerts []alert.Alert) {
			rr.mu.Lock()
			defer rr.mu.Unlock()

			for _, a := range alerts {
				rr.alerts = append(rr.alerts, timedAlert{a, clock.Now()})
			}
		})
	}()

	return rr
}

// step waits until the round is sleeping before a recheck, then moves the
// fake clock past it. It fails when the round ends instead.
func (rr *recheckRound) step(t *testing.T) {
	t.Helper()

	require.Eventually(t, func() bool {
		select {
		case <-rr.done:
			t.Fatal("the round ended; no recheck was waiting")
		default:
		}

		return rr.clock.HasWaiters()
	}, 5*time.Second, time.Millisecond)

	rr.clock.Step(recheckInterval)
}

func (rr *recheckRound) wait(t *testing.T) {
	t.Helper()

	select {
	case <-rr.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the round did not end")
	}
}

// named returns the reported alerts of one alertname.
func (rr *recheckRound) named(name string) []timedAlert {
	rr.mu.Lock()
	defer rr.mu.Unlock()

	var out []timedAlert

	for _, a := range rr.alerts {
		if a.Labels[alert.LabelAlertName] == name {
			out = append(out, a)
		}
	}

	return out
}

func newRecheckRule(t *testing.T, gw *scriptedGateway) (*EndpointUnavailable, *clocktesting.FakeClock) {
	t.Helper()

	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)

	store := &fakeProbeStorage{endpoints: []v1.Endpoint{endpoint("ep", v1.TextGenerationModelTask, nil)}}
	clock := clocktesting.NewFakeClock(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))

	rule := NewEndpointUnavailable(store, srv.URL, "", nil, nil)
	rule.now = clock.Now
	rule.after = clock.After

	return rule, clock
}

// A single failure that the recheck finds gone raises nothing, and the next
// round goes back to one probe a minute.
func TestRecheckClearsASingleFailure(t *testing.T) {
	gw := &scriptedGateway{rootStatus: http.StatusNotFound, probes: map[string]int{},
		script: map[string][]int{"ep": {http.StatusServiceUnavailable, http.StatusOK}}}
	rule, clock := newRecheckRule(t, gw)

	round := startRound(t, rule, clock)
	round.step(t)
	round.wait(t)

	assert.Equal(t, 2, gw.count("ep"), "one probe and one recheck")
	// Nothing fires; every success reports a resolve.
	reported := round.named(AlertEndpointUnavailable)
	require.Len(t, reported, 1)
	assert.True(t, reported[0].Resolved)

	next := startRound(t, rule, clock)
	next.wait(t)

	assert.Equal(t, 3, gw.count("ep"), "a healthy endpoint is probed once a round")
	assert.False(t, clock.HasWaiters(), "no recheck is scheduled")

	reported = next.named(AlertEndpointUnavailable)
	require.Len(t, reported, 1)
	assert.True(t, reported[0].Resolved)
}

// Three failures in a row fire 30 seconds after the first was seen, without
// waiting for the next round, and rechecks stop once the alert fires.
func TestRecheckFiresWithinThirtySeconds(t *testing.T) {
	gw := &scriptedGateway{rootStatus: http.StatusNotFound, probes: map[string]int{},
		script: map[string][]int{"ep": {http.StatusServiceUnavailable}}}
	rule, clock := newRecheckRule(t, gw)

	round := startRound(t, rule, clock)
	round.step(t)
	round.step(t)
	round.wait(t)

	fired := round.named(AlertEndpointUnavailable)
	require.Len(t, fired, 1)
	assert.False(t, fired[0].Resolved)
	assert.Equal(t, "3", fired[0].Annotations[AnnotationFailures])
	assert.Equal(t, 2*recheckInterval, fired[0].at.Sub(round.started))
	assert.Equal(t, 3, gw.count("ep"))

	// A firing endpoint is probed once a round, and recovers back to that cadence.
	next := startRound(t, rule, clock)
	next.wait(t)
	assert.Equal(t, 4, gw.count("ep"))
	require.Len(t, next.named(AlertEndpointUnavailable), 1, "refreshed")

	gw.mu.Lock()
	gw.script["ep"] = []int{http.StatusOK}
	gw.mu.Unlock()

	recovered := startRound(t, rule, clock)
	recovered.wait(t)
	assert.Equal(t, 5, gw.count("ep"))
	resolved := recovered.named(AlertEndpointUnavailable)
	require.Len(t, resolved, 1)
	assert.True(t, resolved[0].Resolved)

	again := startRound(t, rule, clock)
	again.wait(t)
	assert.Equal(t, 6, gw.count("ep"))
	assert.False(t, clock.HasWaiters())
}

// Once the gateway has answered, its check is rechecked the same way: three
// failures in a row fire GatewayUnreachable, and endpoints are not probed meanwhile.
func TestRecheckGatewayFiresWithinThirtySeconds(t *testing.T) {
	gw := &scriptedGateway{rootStatus: http.StatusNotFound, probes: map[string]int{},
		script: map[string][]int{"ep": {http.StatusOK}}}
	rule, clock := newRecheckRule(t, gw)

	startRound(t, rule, clock).wait(t)

	gw.mu.Lock()
	gw.rootStatus, gw.rootChecks = http.StatusBadGateway, 0
	gw.mu.Unlock()

	round := startRound(t, rule, clock)
	round.step(t)
	round.step(t)
	round.wait(t)

	fired := firingNamed(round, AlertGatewayUnreachable)
	require.Len(t, fired, 1)
	assert.Equal(t, 2*recheckInterval, fired[0].at.Sub(round.started))
	assert.Equal(t, 3, gw.rootChecks)
	assert.Equal(t, 1, gw.count("ep"), "only the first round probed the endpoint")
}

// A gateway that has not answered yet in this leader term, as on a restart of
// the whole stack, fires only after gatewayStartGrace, though it is checked as often.
func TestRecheckGatewayDownAtStartFiresAfterTheGrace(t *testing.T) {
	gw := &scriptedGateway{rootStatus: http.StatusBadGateway, probes: map[string]int{},
		script: map[string][]int{"ep": {http.StatusOK}}}
	rule, clock := newRecheckRule(t, gw)

	round := startRound(t, rule, clock)

	for range int(gatewayStartGrace/recheckInterval) - 1 {
		round.step(t)
	}

	assert.Empty(t, firingNamed(round, AlertGatewayUnreachable), "fired before the grace")

	round.step(t)
	round.wait(t)

	fired := firingNamed(round, AlertGatewayUnreachable)
	require.Len(t, fired, 1)
	assert.Equal(t, gatewayStartGrace, fired[0].at.Sub(round.started))
}

// firingNamed returns the reported firing alerts of one alertname.
func firingNamed(rr *recheckRound, name string) []timedAlert {
	var out []timedAlert

	for _, a := range rr.named(name) {
		if !a.Resolved {
			out = append(out, a)
		}
	}

	return out
}

// A recheck still waiting when the round ends is dropped: the round ends on
// time, and the next round's regular probe takes its place.
func TestRecheckEndsWithTheRound(t *testing.T) {
	gw := &scriptedGateway{rootStatus: http.StatusNotFound, probes: map[string]int{},
		script: map[string][]int{"ep": {http.StatusServiceUnavailable}}}
	rule, _ := newRecheckRule(t, gw)
	rule.after = time.After
	rule.probeTimeout = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := evaluate(rule, ctx)
	require.NoError(t, err)

	assert.Less(t, time.Since(start), 2*time.Second, "the round did not run past its deadline")
	assert.Equal(t, 1, gw.count("ep"))
	assert.Equal(t, 1, rule.tracker.states["default/ep"].failures)
}
