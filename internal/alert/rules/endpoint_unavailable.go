package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

	LabelEndpoint = "endpoint"
	LabelSeverity = "severity"

	severityCritical = "critical"

	probeInterval = time.Minute
	probeTimeout  = 30 * time.Second
	// probeFailureThreshold consecutive failed probes fire the alert; one
	// success resolves it.
	probeFailureThreshold = 3
	// probeConcurrency bounds parallel probes; up to this many hung endpoints
	// are all probed within one round.
	probeConcurrency    = 32
	probeErrorBodyLimit = 256
)

// EndpointProbeStorage is what the rule reads.
type EndpointProbeStorage interface {
	ListEndpoint(option storage.ListOption) ([]v1.Endpoint, error)
	GenericQuery(table string, selectFields string, filters []storage.Filter, result interface{}) error
}

// EndpointUnavailableOptions configure the endpoint probe rule.
type EndpointUnavailableOptions struct {
	Storage EndpointProbeStorage
	// GatewayURL is the gateway proxy as reachable from neutree-core.
	GatewayURL string
	// ProbeKey is the credential of the gateway's probe consumer, whose
	// requests are left out of usage, billing and traces.
	ProbeKey string
	// Ready reports whether the gateway has the probe consumer; rounds before
	// that are skipped.
	Ready func() bool
}

// EndpointUnavailable sends a minimal inference request to every endpoint on
// our clusters through the gateway, the path users take. It reads no cluster
// API, so a control plane that has lost a cluster's API does not alarm while
// the data plane still serves. When the gateway itself is unreachable it
// raises one global GatewayUnreachable instead of counting endpoint failures.
type EndpointUnavailable struct {
	opts         EndpointUnavailableOptions
	client       *http.Client
	now          func() time.Time
	probeTimeout time.Duration
	concurrency  int
	tracker      *probeTracker
	gateway      *probeTracker
}

func NewEndpointUnavailable(opts EndpointUnavailableOptions) *EndpointUnavailable {
	return &EndpointUnavailable{
		opts:         opts,
		client:       &http.Client{Timeout: probeTimeout},
		now:          time.Now,
		probeTimeout: probeTimeout,
		concurrency:  probeConcurrency,
		tracker:      newProbeTracker(probeFailureThreshold),
		gateway:      newProbeTracker(probeFailureThreshold),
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
	workspace string
	name      string
	path      string
	body      []byte
}

func (t *probeTarget) key() string {
	return t.workspace + "/" + t.name
}

func (r *EndpointUnavailable) Evaluate(ctx context.Context) ([]alert.PostableAlert, error) {
	if r.opts.Ready != nil && !r.opts.Ready() {
		return nil, nil
	}

	now := r.now()

	if err := r.checkGateway(ctx); err != nil {
		var alerts []alert.PostableAlert
		if r.gateway.observe(gatewayKey, err.Error()) == verdictFire {
			alerts = append(alerts, gatewayUnreachableAlert(err.Error()))
		}

		// Keep what was already firing open; the gateway outage says nothing new about it.
		for _, key := range r.tracker.firingKeys() {
			workspace, name, _ := strings.Cut(key, "/")
			alerts = append(alerts, endpointUnavailableAlert(workspace, name, r.tracker.lastError(key)))
		}

		return alerts, nil
	}

	var alerts []alert.PostableAlert
	if r.gateway.observe(gatewayKey, "") == verdictResolve {
		alerts = append(alerts, resolved(gatewayUnreachableAlert(""), now))
	}

	endpoints, err := r.opts.Storage.ListEndpoint(storage.ListOption{})
	if err != nil {
		return alerts, errors.Wrap(err, "failed to list endpoints")
	}

	targets := make(map[string]*probeTarget)

	for i := range endpoints {
		if t := targetOf(&endpoints[i]); t != nil {
			targets[t.key()] = t
		}
	}

	r.tracker.retain(targets)

	results := r.probeAll(ctx, targets)

	// A target left unprobed this round keeps its count; a firing one stays refreshed.
	for _, key := range r.tracker.firingKeys() {
		if _, probed := results[key]; !probed {
			t := targets[key]
			alerts = append(alerts, endpointUnavailableAlert(t.workspace, t.name, r.tracker.lastError(key)))
		}
	}

	for key, errMsg := range results {
		t := targets[key]

		switch r.tracker.observe(key, errMsg) {
		case verdictFire:
			alerts = append(alerts, endpointUnavailableAlert(t.workspace, t.name, errMsg))
		case verdictResolve:
			alerts = append(alerts, resolved(endpointUnavailableAlert(t.workspace, t.name, ""), now))
		case verdictNone:
		}
	}

	// Close alerts of endpoints no longer probed (deleted, paused, scaled to
	// zero, or no longer probeable), including those raised before a leader change.
	orphans, err := r.orphanAlerts(targets, now)
	if err != nil {
		return alerts, err
	}

	return append(alerts, orphans...), nil
}

const gatewayKey = "gateway"

// targetOf returns the probe for an endpoint, or nil when it is not probed:
// deleted or being deleted, paused or scaled to zero, never Running, or with
// no task a probe request exists for. An endpoint once Running stays a target
// in every other phase: a controller that cannot reach the cluster may report
// any phase while the data plane serves, and a rollout (Deploying) or a crash
// loop does not make a failing endpoint less unavailable to its users.
func targetOf(ep *v1.Endpoint) *probeTarget {
	if ep.Metadata == nil || ep.Metadata.DeletionTimestamp != "" || ep.Spec == nil || ep.Status == nil {
		return nil
	}

	if ep.Spec.Replicas.Num != nil && *ep.Spec.Replicas.Num <= 0 {
		return nil
	}

	// ServiceURL is set on the first Running observation and kept since, so a
	// new endpoint is not probed during its first deployment.
	if ep.Status.ServiceURL == "" {
		return nil
	}

	switch ep.Status.Phase {
	case v1.EndpointPhasePAUSED, v1.EndpointPhaseDELETING, v1.EndpointPhaseDELETED:
		return nil
	default:
	}

	if ep.Spec.Model == nil {
		return nil
	}

	model := ep.Spec.Model.Name
	if len(ep.Status.ServedModels) > 0 && ep.Status.ServedModels[0] != "" {
		model = ep.Status.ServedModels[0]
	}

	path, body := probeRequest(ep.Spec.Model.Task, model)
	if path == "" {
		return nil
	}

	return &probeTarget{
		workspace: ep.Metadata.Workspace,
		name:      ep.Metadata.Name,
		path:      path,
		body:      body,
	}
}

// probeRequest is the smallest real inference request for a task.
func probeRequest(task, model string) (string, []byte) {
	var (
		path string
		req  map[string]interface{}
	)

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
		return "", nil
	}

	body, _ := json.Marshal(req) //nolint:errchkjson

	return path, body
}

// probeAll probes targets concurrently; the result maps each probed key to ""
// on success or the failure. A probe that could not get its full timeout
// before ctx's deadline is not started, and one cut short by ctx is dropped,
// so the end of a round never counts as a failure.
func (r *EndpointUnavailable) probeAll(ctx context.Context, targets map[string]*probeTarget) map[string]string {
	results := make(map[string]string, len(targets))

	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, r.concurrency)
	)

	for key, t := range targets {
		wg.Add(1)

		go func(key string, t *probeTarget) {
			defer wg.Done()

			sem <- struct{}{}
			defer func() { <-sem }()

			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < r.probeTimeout {
				return
			}

			errMsg := ""
			if err := r.probe(ctx, t); err != nil {
				errMsg = err.Error()
			}

			if ctx.Err() != nil {
				return
			}

			mu.Lock()
			results[key] = errMsg
			mu.Unlock()
		}(key, t)
	}

	wg.Wait()

	return results
}

func (r *EndpointUnavailable) probe(ctx context.Context, t *probeTarget) error {
	ctx, cancel := context.WithTimeout(ctx, r.probeTimeout)
	defer cancel()

	target := strings.TrimRight(r.opts.GatewayURL, "/") +
		"/workspace/" + url.PathEscape(t.workspace) + "/endpoint/" + url.PathEscape(t.name) + t.path

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(t.body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.opts.ProbeKey)
	req.Header.Set("User-Agent", "neutree-alert-probe")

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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(r.opts.GatewayURL, "/")+"/", nil)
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

	err := r.opts.Storage.GenericQuery(storage.ALERT_TABLE, "labels", []storage.Filter{
		{Column: "alertname", Operator: "eq", Value: AlertEndpointUnavailable},
		{Column: "source", Operator: "eq", Value: SourcePrefix + EndpointUnavailableRule},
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

		alerts = append(alerts, alert.PostableAlert{Labels: labels, EndsAt: now})
	}

	return alerts, nil
}

func endpointUnavailableAlert(workspace, name, errMsg string) alert.PostableAlert {
	a := alert.PostableAlert{
		Labels: map[string]string{
			alert.LabelAlertName: AlertEndpointUnavailable,
			alert.LabelWorkspace: workspace,
			LabelEndpoint:        name,
			LabelSeverity:        severityCritical,
		},
		Annotations: map[string]string{
			"summary": fmt.Sprintf("Endpoint %s/%s is unavailable", workspace, name),
		},
	}

	if errMsg != "" {
		a.Annotations["description"] = fmt.Sprintf(
			"%d consecutive inference requests through the gateway failed. Last error: %s", probeFailureThreshold, errMsg)
	}

	return a
}

func gatewayUnreachableAlert(errMsg string) alert.PostableAlert {
	a := alert.PostableAlert{
		Labels: map[string]string{
			alert.LabelAlertName: AlertGatewayUnreachable,
			LabelSeverity:        severityCritical,
		},
		Annotations: map[string]string{
			"summary": "The inference gateway is unreachable",
		},
	}

	if errMsg != "" {
		a.Annotations["description"] = "Endpoint probes are paused until the gateway answers again. Last error: " + errMsg
	}

	return a
}

func resolved(a alert.PostableAlert, now time.Time) alert.PostableAlert {
	a.EndsAt = now
	return a
}
