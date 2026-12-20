package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	EndpointUnavailableRule = "endpoint-unavailable"

	AlertEndpointUnavailable = "EndpointUnavailable"
	AlertGatewayUnreachable  = "GatewayUnreachable"

	LabelEndpoint = alert.LabelEndpoint
	LabelSeverity = "severity"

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
)

// EndpointProbeStorage is what the rule reads.
type EndpointProbeStorage interface {
	ListEndpoint(option storage.ListOption) ([]v1.Endpoint, error)
	GenericQuery(table string, selectFields string, filters []storage.Filter, result interface{}) error
}

// EndpointUnavailable sends a minimal inference request to every endpoint on
// our clusters through the gateway, the path users take, and reads no cluster
// API. When the gateway itself is unreachable it raises one global
// GatewayUnreachable instead of counting endpoint failures.
type EndpointUnavailable struct {
	storage EndpointProbeStorage
	// gatewayURL is the gateway proxy as reachable from neutree-core.
	gatewayURL string
	// probeKey authenticates as the gateway's unmetered probe consumer.
	probeKey string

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

func NewEndpointUnavailable(store EndpointProbeStorage, gatewayURL, probeKey string) *EndpointUnavailable {
	return &EndpointUnavailable{
		storage:         store,
		gatewayURL:      strings.TrimRight(gatewayURL, "/"),
		probeKey:        probeKey,
		client:          &http.Client{Timeout: probeTimeout},
		now:             time.Now,
		after:           time.After,
		probeTimeout:    probeTimeout,
		recheckInterval: recheckInterval,
		concurrency:     probeConcurrency,
		tracker:         newProbeTracker(probeFailureThreshold, endpointUnavailableAlert),
		gateway:         newProbeTracker(probeFailureThreshold, gatewayUnreachableAlert),
	}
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

func (r *EndpointUnavailable) Evaluate(ctx context.Context, report func([]alert.PostableAlert)) error {
	gatewayAlert, up := r.awaitGateway(ctx, report)
	if !up {
		return nil
	}

	var alerts []alert.PostableAlert
	if gatewayAlert != nil {
		alerts = append(alerts, *gatewayAlert)
	}

	endpoints, err := r.storage.ListEndpoint(storage.ListOption{})
	if err != nil {
		report(alerts)
		return errors.Wrap(err, "failed to list endpoints")
	}

	targets := make(map[string]*probeTarget)

	for i := range endpoints {
		if t := targetOf(&endpoints[i]); t != nil {
			targets[t.key()] = t
		}
	}

	r.tracker.retain(maps.Keys(targets))

	r.probeAll(ctx, targets, func(firstPass []alert.PostableAlert) []alert.PostableAlert {
		// Close alerts of endpoints no longer probed, including those raised before a leader change.
		orphans, orphanErr := r.orphanAlerts(targets, r.now())
		err = orphanErr

		return append(append(alerts, firstPass...), orphans...)
	}, report)

	return err
}

// awaitGateway checks the gateway, and after a failure rechecks it until it
// answers or GatewayUnreachable fires. It returns the gateway alert to report
// with the round's results, and whether the endpoints can be probed.
func (r *EndpointUnavailable) awaitGateway(ctx context.Context, report func([]alert.PostableAlert)) (*alert.PostableAlert, bool) {
	refreshed := false

	for {
		err := r.checkGateway(ctx)

		if ctx.Err() != nil {
			// The round ended; a cut-short check counts for nothing.
			if !refreshed {
				report(r.tracker.refreshFiring(nil))
			}

			return nil, false
		}

		if err == nil {
			return r.gateway.observe(endpointRef{}, "", r.now()), true
		}

		var alerts []alert.PostableAlert
		if a := r.gateway.observe(endpointRef{}, err.Error(), r.now()); a != nil {
			alerts = append(alerts, *a)
		}

		// Keep what was already firing open; the gateway outage says nothing new about it.
		if !refreshed {
			alerts = append(alerts, r.tracker.refreshFiring(nil)...)
			refreshed = true
		}

		report(alerts)

		if r.gateway.isFiring(endpointRef{}) || !r.wait(ctx) {
			return nil, false
		}
	}
}

// wait sleeps for the recheck interval and reports whether a recheck should
// follow: false when rechecks are off or the round ended.
func (r *EndpointUnavailable) wait(ctx context.Context) bool {
	if r.recheckInterval <= 0 {
		return false
	}

	select {
	case <-ctx.Done():
		return false
	case <-r.after(r.recheckInterval):
		return true
	}
}

// targetOf returns the probe of an endpoint that has been Running (ServiceURL is set), or nil. It stays a
// target in every phase but paused or deleted: a controller cut off from its cluster may report any phase.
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

	path, body, ok := probeRequest(ep.Spec.Model.Task, model)
	if !ok {
		return nil
	}

	return &probeTarget{
		endpointRef: endpointRef{workspace: ep.Metadata.Workspace, name: ep.Metadata.Name},
		path:        path,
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

// probeAll probes every target once and rechecks the failed ones. Once every
// first probe is done it reports finish(the first probes' alerts plus refreshes
// of firing targets left unprobed). A recheck follows recheckInterval after a
// failed probe of a target that is not firing, until the target succeeds or
// fires, and its alert is reported at once. At most r.concurrency probes run at
// a time. A first probe without its full timeout left before ctx's deadline is
// skipped, and any probe cut short by ctx is dropped, so the end of a round
// never counts as a failure.
func (r *EndpointUnavailable) probeAll(ctx context.Context, targets map[string]*probeTarget,
	finish func([]alert.PostableAlert) []alert.PostableAlert, report func([]alert.PostableAlert)) {
	var (
		mu        sync.Mutex
		firstPass = make(map[string]string, len(targets))
		alerts    []alert.PostableAlert
		first     sync.WaitGroup
		all       sync.WaitGroup
		slots     = make(chan struct{}, max(r.concurrency, 1))
	)

	// probeOnce returns the probe's error message and whether it counts.
	probeOnce := func(t *probeTarget, recheck bool) (string, bool) {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return "", false
		}

		defer func() { <-slots }()

		if deadline, ok := ctx.Deadline(); ok && !recheck && time.Until(deadline) < r.probeTimeout {
			return "", false
		}

		errMsg := ""
		if err := r.probe(ctx, t); err != nil {
			errMsg = err.Error()
		}

		return errMsg, ctx.Err() == nil
	}

	for _, t := range targets {
		first.Add(1)
		all.Add(1)

		go func() {
			defer all.Done()

			firstDone := false
			doneFirst := func() {
				if !firstDone {
					firstDone = true

					first.Done()
				}
			}

			defer doneFirst()

			for recheck := false; ; recheck = true {
				errMsg, ok := probeOnce(t, recheck)
				if !ok {
					return
				}

				mu.Lock()
				a := r.tracker.observe(t.endpointRef, errMsg, r.now())
				again := errMsg != "" && !r.tracker.isFiring(t.endpointRef)

				if !recheck {
					firstPass[t.key()] = errMsg

					if a != nil {
						alerts = append(alerts, *a)
					}
				}
				mu.Unlock()

				if recheck && a != nil {
					report([]alert.PostableAlert{*a})
				}

				doneFirst()

				if !again || !r.wait(ctx) {
					return
				}
			}
		}()
	}

	first.Wait()

	mu.Lock()
	// A target left unprobed this round keeps its count; a firing one stays refreshed.
	batch := append(r.tracker.refreshFiring(firstPass), alerts...)
	mu.Unlock()

	report(finish(batch))

	all.Wait()
}

func (r *EndpointUnavailable) probe(ctx context.Context, t *probeTarget) error {
	ctx, cancel := context.WithTimeout(ctx, r.probeTimeout)
	defer cancel()

	target := r.gatewayURL + "/workspace/" + url.PathEscape(t.workspace) + "/endpoint/" + url.PathEscape(t.name) + t.path

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(t.body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.probeKey)
	req.Header.Set("User-Agent", "alert-probe")

	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, probeErrorBodyLimit))

	return errors.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(snippet))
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
func (r *EndpointUnavailable) orphanAlerts(targets map[string]*probeTarget, now time.Time) ([]alert.PostableAlert, error) {
	var open []storage.Alert

	err := r.storage.GenericQuery(storage.ALERT_TABLE, "labels", []storage.Filter{
		{Column: "alertname", Operator: "eq", Value: AlertEndpointUnavailable},
		{Column: "source", Operator: "eq", Value: alert.SourcePrefix + EndpointUnavailableRule},
		{Column: "state", Operator: "in", Value: "(" + storage.AlertStateFiring + "," + storage.AlertStateStale + ")"},
	}, &open)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list open endpoint alerts")
	}

	var alerts []alert.PostableAlert

	for i := range open {
		labels := open[i].Labels
		if _, ok := targets[labels[alert.LabelWorkspace]+"/"+labels[LabelEndpoint]]; ok {
			continue
		}

		alerts = append(alerts, alert.PostableAlert{
			Labels:      labels,
			Annotations: map[string]string{alert.AnnotationReason: alert.ReasonProbeFailed},
			EndsAt:      now,
		})
	}

	return alerts, nil
}

func endpointUnavailableAlert(s *probeState) alert.PostableAlert {
	return alert.PostableAlert{
		Labels: map[string]string{
			alert.LabelAlertName: AlertEndpointUnavailable,
			alert.LabelWorkspace: s.workspace,
			LabelEndpoint:        s.name,
			LabelSeverity:        severityCritical,
		},
		Annotations: probeAnnotations(alert.ReasonProbeFailed, s),
	}
}

func gatewayUnreachableAlert(s *probeState) alert.PostableAlert {
	return alert.PostableAlert{
		Labels: map[string]string{
			alert.LabelAlertName: AlertGatewayUnreachable,
			LabelSeverity:        severityCritical,
		},
		Annotations: probeAnnotations(alert.ReasonGatewayUnreachable, s),
	}
}

// probeAnnotations are the structured fields of a probe alert; a resolved
// state (no failures) carries the reason only.
func probeAnnotations(reason string, s *probeState) map[string]string {
	annotations := map[string]string{alert.AnnotationReason: reason}

	if s.failures > 0 {
		annotations[alert.AnnotationFailures] = strconv.Itoa(s.failures)
		annotations[alert.AnnotationLastError] = s.lastErr
	}

	return annotations
}
