package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/gateway"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	EndpointUnavailableRule = "endpoint-unavailable"

	AlertEndpointUnavailable = "EndpointUnavailable"
	AlertGatewayUnreachable  = "GatewayUnreachable"

	LabelSeverity = "severity"

	AnnotationFailures  = "failures"
	AnnotationLastError = "last_error"

	ReasonProbeFailed        = "probe_failed"
	ReasonGatewayUnreachable = "gateway_unreachable"

	severityCritical = "critical"

	probeInterval = time.Minute
	probeTimeout  = 30 * time.Second
	// recheckInterval is the wait, after a failed probe ends, before the same
	// target is probed again within the round, until it succeeds or fires.
	recheckInterval = 15 * time.Second
	// probeFailureThreshold consecutive failed probes fire the alert; one
	// success resolves it.
	probeFailureThreshold = 3
	// probeConcurrency bounds parallel probes, rechecks included; up to this
	// many hung endpoints are all probed within one round.
	probeConcurrency    = 32
	probeErrorBodyLimit = 256
	// gatewayStartGrace is how long the gateway must stay unreachable to fire
	// before it has answered once in this leader term: on a restart of the
	// whole stack the gateway may come up after neutree-core.
	gatewayStartGrace = 3 * time.Minute
	// refusalLogInterval is the least time between two warnings about the
	// refused probes of one endpoint.
	refusalLogInterval = 10 * time.Minute
)

// EndpointProbeStorage is what the rule reads.
type EndpointProbeStorage interface {
	ListEndpoint(option storage.ListOption) ([]v1.Endpoint, error)
	ListEngine(option storage.ListOption) ([]v1.Engine, error)
	GenericQuery(table string, selectFields string, filters []storage.Filter, result interface{}) error
}

// EndpointUnavailable sends a minimal inference request to every endpoint on
// our clusters through the gateway, the path users take, and reads no cluster
// API. An endpoint that makes no promise to serve such a request is left out,
// because its failure would say nothing. When the gateway itself is
// unreachable it raises one global GatewayUnreachable instead of counting
// endpoint failures.
type EndpointUnavailable struct {
	storage EndpointProbeStorage
	// gatewayURL is the gateway proxy as reachable from neutree-core.
	gatewayURL string
	// probeKey authenticates as the gateway's unmetered probe consumer.
	probeKey string
	// probesReady closes once the probe consumer exists; until then only the
	// gateway is checked. nil means ready.
	probesReady <-chan struct{}
	// syncProbe makes the probe consumer and its credential exist again, for
	// when the gateway no longer knows the credential; nil turns that off.
	syncProbe func() error

	client       *http.Client
	now          func() time.Time
	after        func(time.Duration) <-chan time.Time
	probeTimeout time.Duration
	// recheckInterval of zero turns rechecks off.
	recheckInterval time.Duration
	concurrency     int
	tracker         *probeTracker
	gateway         *probeTracker
}

func NewEndpointUnavailable(store EndpointProbeStorage, gatewayURL, probeKey string, probesReady <-chan struct{},
	syncProbe func() error) *EndpointUnavailable {
	r := &EndpointUnavailable{
		storage:         store,
		gatewayURL:      strings.TrimRight(gatewayURL, "/"),
		probeKey:        probeKey,
		probesReady:     probesReady,
		syncProbe:       syncProbe,
		client:          &http.Client{Timeout: probeTimeout, Transport: probeTransport()},
		now:             time.Now,
		after:           time.After,
		probeTimeout:    probeTimeout,
		recheckInterval: recheckInterval,
		concurrency:     probeConcurrency,
	}

	now := func() time.Time { return r.now() }
	r.tracker = newProbeTracker(probeFailureThreshold, now, endpointUnavailableAlert)
	r.gateway = newProbeTracker(probeFailureThreshold, now, gatewayUnreachableAlert)
	// Lifted once the gateway answers; the rule is built anew each leader term.
	r.gateway.minDown = gatewayStartGrace

	return r
}

// probeTransport keeps enough idle connections for every concurrent probe,
// since they all go to the one gateway host.
func probeTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck
	t.MaxIdleConns = probeConcurrency
	t.MaxIdleConnsPerHost = probeConcurrency

	return t
}

func (r *EndpointUnavailable) Name() string {
	return EndpointUnavailableRule
}

func (r *EndpointUnavailable) Interval() time.Duration {
	return probeInterval
}

// probeTarget is one endpoint to probe.
type probeTarget struct {
	endpointRef
	path string
	body []byte
}

// probeResult is a finished probe: errMsg is empty on success. refused is
// the status of a probe the gateway itself turned away, which says nothing
// about the endpoint, or 0.
type probeResult struct {
	target  *probeTarget
	errMsg  string
	refused int
	at      time.Time
}

func (r *EndpointUnavailable) Evaluate(ctx context.Context, report func([]alert.Alert)) error {
	gatewayAlert, up := r.awaitGateway(ctx, report)
	if !up {
		return nil
	}

	var alerts []alert.Alert
	if gatewayAlert != nil {
		alerts = append(alerts, *gatewayAlert)
	}

	if !r.probesAreReady() {
		report(alerts)
		return nil
	}

	endpoints, err := r.storage.ListEndpoint(storage.ListOption{})
	if err != nil {
		report(alerts)
		return errors.Wrap(err, "failed to list endpoints")
	}

	optedOut, err := r.enginesWithoutInference()
	if err != nil {
		// Neither probe nor resolve on a guess about what the engines serve.
		report(alerts)
		return err
	}

	targets := make(map[string]*probeTarget)

	for i := range endpoints {
		if optedOut[engineVersionOf(&endpoints[i])] {
			continue
		}

		if t := targetOf(&endpoints[i]); t != nil {
			targets[t.key()] = t
		}
	}

	r.tracker.retain(maps.Keys(targets))

	// Close alerts of endpoints no longer probed, including those raised before a leader change.
	orphans, orphanErr := r.orphanAlerts(targets)

	results := r.probeAll(ctx, targets)

	probed := make(map[string]string, len(results))
	var observed []alert.Alert
	var failed []probeResult
	unknownCredential := false

	for _, res := range results {
		if res.refused != 0 {
			r.tracker.refused(res.target.endpointRef)
			r.warnRefused(res.target, res.errMsg)
			unknownCredential = unknownCredential || res.refused == http.StatusUnauthorized

			continue
		}

		probed[res.target.key()] = res.errMsg

		if a := r.tracker.observe(res.target.endpointRef, res.errMsg); a != nil {
			observed = append(observed, *a)
		}

		if res.errMsg != "" && !r.tracker.isFiring(res.target.endpointRef) {
			failed = append(failed, res)
		}
	}

	// A target left unprobed or refused this round keeps its count; a firing
	// one stays refreshed for a few refused rounds.
	alerts = append(alerts, r.tracker.refreshFiring(probed)...)
	alerts = append(alerts, observed...)
	report(append(alerts, orphans...))

	if unknownCredential && r.syncProbe != nil {
		// Kong lost the probe credential, e.g. its database was restored.
		if err := r.syncProbe(); err != nil {
			klog.Warningf("Failed to set up the alert probe consumer again after the gateway refused its credential: %v", err)
		}
	}

	r.recheckAll(ctx, failed, report)

	return orphanErr
}

// awaitGateway checks the gateway, and after a failure rechecks it until it
// answers or GatewayUnreachable fires. It returns the gateway alert to report
// with the round's results, and whether the endpoints can be probed.
func (r *EndpointUnavailable) awaitGateway(ctx context.Context, report func([]alert.Alert)) (*alert.Alert, bool) {
	err := r.checkGateway(ctx)

	if ctx.Err() != nil {
		// The round ended; a cut-short check counts for nothing.
		report(r.tracker.refreshFiring(nil))
		return nil, false
	}

	// Keep what was already firing open; the gateway outage says nothing new about it.
	var refreshed []alert.Alert
	if err != nil {
		refreshed = r.tracker.refreshFiring(nil)
	}

	for err != nil {
		var alerts []alert.Alert
		if a := r.gateway.observe(endpointRef{}, err.Error()); a != nil {
			alerts = append(alerts, *a)
		}

		report(append(alerts, refreshed...))
		refreshed = nil

		if r.gateway.isFiring(endpointRef{}) || !r.wait(ctx, r.recheckInterval) {
			return nil, false
		}

		if err = r.checkGateway(ctx); ctx.Err() != nil {
			return nil, false
		}
	}

	r.gateway.minDown = 0

	return r.gateway.observe(endpointRef{}, ""), true
}

func (r *EndpointUnavailable) probesAreReady() bool {
	if r.probesReady == nil {
		return true
	}

	select {
	case <-r.probesReady:
		return true
	default:
		return false
	}
}

// wait sleeps for d and reports whether a recheck should follow: false when
// rechecks are off or the round ended.
func (r *EndpointUnavailable) wait(ctx context.Context, d time.Duration) bool {
	if r.recheckInterval <= 0 {
		return false
	}

	if d <= 0 {
		return ctx.Err() == nil
	}

	select {
	case <-ctx.Done():
		return false
	case <-r.after(d):
		return true
	}
}

// engineVersionRef names one version of a workspace's engine.
type engineVersionRef struct {
	workspace, engine, version string
}

func engineVersionOf(ep *v1.Endpoint) engineVersionRef {
	if ep.Metadata == nil || ep.Spec == nil || ep.Spec.Engine == nil {
		return engineVersionRef{}
	}

	return engineVersionRef{workspace: ep.Metadata.Workspace, engine: ep.Spec.Engine.Engine, version: ep.Spec.Engine.Version}
}

// playgroundDisabled matches engines with a version that declares no Playground.
// The full list carries every deploy template, too much to read each round.
const playgroundDisabled = `[{"capabilities":{"playground":{"enabled":false}}}]`

// enginesWithoutInference returns the engine versions that declare no
// Playground, i.e. do not promise the inference API a probe calls, such as one
// that runs arbitrary HTTP workloads. The model task cannot tell: every engine
// has to declare one.
func (r *EndpointUnavailable) enginesWithoutInference() (map[engineVersionRef]bool, error) {
	engines, err := r.storage.ListEngine(storage.ListOption{
		Filters: []storage.Filter{{Column: "spec->versions", Operator: "cs", Value: playgroundDisabled}},
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list engines")
	}

	refs := make(map[engineVersionRef]bool)

	for i := range engines {
		if engines[i].Metadata == nil || engines[i].Spec == nil {
			continue
		}

		for _, version := range engines[i].Spec.Versions {
			if version != nil && !version.ResolvePlayground().Enabled {
				refs[engineVersionRef{engines[i].Metadata.Workspace, engines[i].Metadata.Name, version.Version}] = true
			}
		}
	}

	return refs, nil
}

// targetOf returns the probe of an endpoint that has been Running since it was deployed or last resumed
// (ServiceURL is set), or nil. It stays a target in every phase but paused or deleted: a controller cut off
// from its cluster may report any phase.
func targetOf(ep *v1.Endpoint) *probeTarget {
	if ep.Metadata == nil || ep.Metadata.DeletionTimestamp != "" || ep.Spec == nil || ep.Spec.Model == nil ||
		ep.Status == nil || ep.Status.ServiceURL == "" {
		return nil
	}

	if ep.Spec.Replicas.Num != nil && *ep.Spec.Replicas.Num <= 0 {
		return nil
	}

	switch ep.Status.Phase {
	case v1.EndpointPhasePAUSED, v1.EndpointPhaseDELETING, v1.EndpointPhaseDELETED:
		return nil
	}

	model := ep.Spec.Model.Name
	if len(ep.Status.ServedModels) > 0 && ep.Status.ServedModels[0] != "" {
		model = ep.Status.ServedModels[0]
	}

	// Every inference request names a model.
	if model == "" {
		return nil
	}

	path, body, ok := probeRequest(ep.Spec.Model.Task, model)
	if !ok {
		return nil
	}

	return &probeTarget{
		endpointRef: endpointRef{workspace: ep.Metadata.Workspace, name: ep.Metadata.Name},
		path:        gateway.EndpointRoutePath(ep) + path,
		body:        body,
	}
}

// probeRequest is the smallest real inference request for a task.
func probeRequest(task, model string) (path string, body []byte, ok bool) {
	var req map[string]interface{}

	switch task {
	case v1.TextGenerationModelTask:
		path = v1.RouteTypeChatCompletions
		req = map[string]interface{}{
			"model":      model,
			"messages":   []map[string]string{{"role": "user", "content": "ping"}},
			"max_tokens": 1,
			"stream":     false,
		}
	case v1.TextEmbeddingModelTask:
		path = v1.RouteTypeEmbeddings
		req = map[string]interface{}{"model": model, "input": "ping"}
	case v1.TextRerankModelTask:
		path = v1.RouteTypeRerank
		req = map[string]interface{}{"model": model, "query": "ping", "documents": []string{"pong"}}
	default:
		return "", nil, false
	}

	body, _ = json.Marshal(req) //nolint:errchkjson

	return path, body, true
}

// probeAll probes every target once, at most r.concurrency at a time, and
// returns the probes that count. A probe without its full timeout left before
// ctx's deadline is skipped, and one cut short by ctx is dropped, so the end
// of a round never counts as a failure.
func (r *EndpointUnavailable) probeAll(ctx context.Context, targets map[string]*probeTarget) []probeResult {
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		results []probeResult
		queue   = make(chan *probeTarget)
	)

	for range min(max(r.concurrency, 1), len(targets)) {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for t := range queue {
				if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < r.probeTimeout {
					continue
				}

				errMsg, refused := r.probe(ctx, t)

				if ctx.Err() != nil {
					continue
				}

				mu.Lock()
				results = append(results, probeResult{target: t, errMsg: errMsg, refused: refused, at: r.now()})
				mu.Unlock()
			}
		}()
	}

	for _, t := range targets {
		queue <- t
	}

	close(queue)
	wg.Wait()

	return results
}

// recheckAll probes each failed target again recheckInterval after its last
// failure, until it succeeds or fires, and reports that alert at once. At most
// r.concurrency rechecks run at a time, and a recheck cut short by ctx is dropped.
func (r *EndpointUnavailable) recheckAll(ctx context.Context, failed []probeResult, report func([]alert.Alert)) {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, max(r.concurrency, 1))
	)

	for _, res := range failed {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for last := res.at; r.wait(ctx, r.recheckInterval-r.now().Sub(last)); last = r.now() {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					return
				}

				errMsg, refused := r.probe(ctx, res.target)

				<-slots

				if ctx.Err() != nil {
					return
				}

				mu.Lock()

				if refused != 0 {
					r.warnRefused(res.target, errMsg)
					mu.Unlock()

					return
				}

				a := r.tracker.observe(res.target.endpointRef, errMsg)
				again := errMsg != "" && !r.tracker.isFiring(res.target.endpointRef)
				mu.Unlock()

				if a != nil {
					report([]alert.Alert{*a})
				}

				if !again {
					return
				}
			}
		}()
	}

	wg.Wait()
}

// probe returns the probe's error message, empty on success, and the status
// with which the gateway refused the probe itself, or 0.
func (r *EndpointUnavailable) probe(ctx context.Context, t *probeTarget) (string, int) {
	refused, err := r.send(ctx, t)
	if err != nil {
		return err.Error(), refused
	}

	return "", 0
}

// warnRefused logs a refused probe, at most once every refusalLogInterval per endpoint.
func (r *EndpointUnavailable) warnRefused(t *probeTarget, errMsg string) {
	if r.tracker.warnRefused(t.endpointRef) {
		klog.Warningf("Alert probe of endpoint %s is refused by the gateway, so its alert state is unknown: %s",
			t.key(), errMsg)
	}
}

func (r *EndpointUnavailable) send(ctx context.Context, t *probeTarget) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, r.probeTimeout)
	defer cancel()

	target := r.gatewayURL + t.path

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(t.body))
	if err != nil {
		return 0, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.probeKey)
	req.Header.Set("User-Agent", "alert-probe")

	resp, err := r.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return 0, nil
	}

	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, probeErrorBodyLimit))

	refused := 0
	if refusedByGateway(resp) {
		refused = resp.StatusCode
	}

	return refused, errors.Errorf("HTTP %d: %s", resp.StatusCode, alert.SanitizeText(string(bytes.TrimSpace(snippet))))
}

// kongUpstreamLatency is a header Kong adds only to answers it proxied from
// the upstream, not to the ones its own plugins send.
const kongUpstreamLatency = "X-Kong-Upstream-Latency"

// refusedByGateway reports a 401 or 403 that the gateway sent itself, e.g.
// while the probe consumer's ACL is not yet on the route. An engine's own 401
// or 403 is proxied and counts as a failure. With Kong's latency headers
// turned off every 401 and 403 looks refused.
func refusedByGateway(resp *http.Response) bool {
	return (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) &&
		resp.Header.Get(kongUpstreamLatency) == ""
}

// checkGateway fails only when the gateway cannot be reached at all; any HTTP
// answer, such as Kong's 404 for an unrouted path, means it is up.
func (r *EndpointUnavailable) checkGateway(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.gatewayURL+"/", nil)
	if err != nil {
		return err
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, probeErrorBodyLimit))

	if resp.StatusCode >= 500 {
		return errors.Errorf("gateway answered HTTP %d", resp.StatusCode)
	}

	return nil
}

// orphanAlerts resolves this rule's open alerts whose endpoint is no longer a target.
func (r *EndpointUnavailable) orphanAlerts(targets map[string]*probeTarget) ([]alert.Alert, error) {
	var open []storage.Alert

	err := r.storage.GenericQuery(storage.ALERT_TABLE, "labels", []storage.Filter{
		{Column: "alertname", Operator: "eq", Value: AlertEndpointUnavailable},
		{Column: "source", Operator: "eq", Value: alert.SourcePrefix + EndpointUnavailableRule},
		{Column: "state", Operator: "in", Value: "(" + storage.AlertStateFiring + "," + storage.AlertStateStale + ")"},
	}, &open)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list open endpoint alerts")
	}

	var alerts []alert.Alert

	for i := range open {
		labels := open[i].Labels
		if _, ok := targets[labels[alert.LabelWorkspace]+"/"+labels[alert.LabelEndpoint]]; ok {
			continue
		}

		alerts = append(alerts, alert.Alert{
			Labels:      labels,
			Annotations: map[string]string{alert.AnnotationReason: ReasonProbeFailed},
			Resolved:    true,
		})
	}

	return alerts, nil
}

func endpointUnavailableAlert(s *probeState) alert.Alert {
	return alert.Alert{
		Labels: map[string]string{
			alert.LabelAlertName: AlertEndpointUnavailable,
			alert.LabelWorkspace: s.workspace,
			alert.LabelEndpoint:  s.name,
			LabelSeverity:        severityCritical,
		},
		Annotations: probeAnnotations(ReasonProbeFailed, s),
	}
}

func gatewayUnreachableAlert(s *probeState) alert.Alert {
	return alert.Alert{
		Labels: map[string]string{
			alert.LabelAlertName: AlertGatewayUnreachable,
			LabelSeverity:        severityCritical,
		},
		Annotations: probeAnnotations(ReasonGatewayUnreachable, s),
	}
}

// probeAnnotations are the structured fields of a probe alert; a resolved
// state (no failures) carries the reason only.
func probeAnnotations(reason string, s *probeState) map[string]string {
	annotations := map[string]string{alert.AnnotationReason: reason}

	if s.failures > 0 {
		annotations[AnnotationFailures] = strconv.Itoa(s.failures)
		annotations[AnnotationLastError] = s.lastErr
	}

	return annotations
}
