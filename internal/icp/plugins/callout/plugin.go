package callout

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	outcomeErrorOpen = "error_open"
	blockText        = "text"
	blockRefusal     = "refusal"
	blockToolUse     = "tool_use"
	eventBlock       = "block"
	eventBlockEnd    = "block_end"
)

type policyHook struct {
	client    *Client
	initErr   error
	id, stage string
	item      state.PolicyItem
	metrics   *Metrics
}

type invalidPolicyHook struct {
	scope   string
	metrics *Metrics
}

func (p invalidPolicyHook) OnIngress(ic *proxy.IngressContext) error {
	ic.AuditRequired = true

	p.metrics.Errors.Add(1)

	if ic.AuditAI == nil {
		ic.AuditAI = proxy.Record{}
	}

	policy, _ := ic.AuditAI["policy"].(proxy.Record)
	if policy == nil {
		policy = proxy.Record{}
		ic.AuditAI["policy"] = policy
	}

	policy[p.scope+"#ingress"] = proxy.Record{
		"policy_id":  p.scope + "/@invalid",
		"stage":      state.StageIngress,
		"outcome":    "error_close",
		"error_code": "policy_config_invalid",
	}

	return policyFailure(http.StatusServiceUnavailable, "policy_config_invalid", "policy configuration unavailable")
}

func newHooks(cfg *state.ConfigSnapshot, runtime *Runtime, ic *proxy.IngressContext, m *Metrics) []any {
	scopes := []string{"global", "workspace:" + ic.Workspace, "route:" + ic.RouteKey}
	for _, scope := range scopes {
		if cfg.Policies[scope].Invalid {
			return []any{invalidPolicyHook{scope: scope, metrics: m}}
		}
	}

	var plugins []any
	var requests requestCallouts
	var budget streamBudget
	guard := newStreamSlotGuard(runtime)

	for _, scope := range scopes {
		chain := cfg.Policies[scope]
		for _, stage := range state.PolicyStages() {
			for _, item := range chain.Stage(stage) {
				if (stage == state.StageResponse || stage == state.StageResponseStream ||
					stage == state.StageRequest && item.Input == state.InputConversation) &&
					(ic.Wire.Path() == "" || ic.Request.Method != http.MethodPost) {
					continue
				}

				id := scope + "/" + item.ID
				// Keep a stage adapter on invalid deployment configuration so fail_mode is
				// applied and audited at that stage. An absent client can never dial.
				client, initErr := runtime.Client(id+"#"+stage, item)
				h := &policyHook{client: client, initErr: initErr, id: id, stage: stage, item: item, metrics: m}
				var hook any

				switch stage {
				case state.StageIngress:
					hook = ingressCallout{h}
				case state.StageRequest:
					requests = append(requests, h)
					continue
				case state.StageResponse:
					hook = responseCallout{h}
				case state.StageResponseStream:
					hook = newStreamCallout(h, &budget, guard)
				}

				plugins = append(plugins, hook)
			}
		}
	}

	if len(requests) > 0 {
		plugins = append(plugins, requests)
	}

	return plugins
}
func (p *policyHook) key() string { return p.id + "#" + p.stage }

func (p *policyHook) policyAudit(ic *proxy.IngressContext) proxy.Record {
	if ic.AuditAI == nil {
		ic.AuditAI = proxy.Record{}
	}

	policy, _ := ic.AuditAI["policy"].(proxy.Record)
	if policy == nil {
		policy = proxy.Record{}
		ic.AuditAI["policy"] = policy
	}

	return policy
}

func (p *policyHook) audit(ic *proxy.IngressContext, outcome, revision string, tags map[string]string) {
	policy := p.policyAudit(ic)
	key := p.key()

	rec, _ := policy[key].(proxy.Record)
	if rec == nil {
		rec = proxy.Record{"policy_id": p.id, "stage": p.stage}
		policy[key] = rec
	}

	rec["outcome"] = outcome
	if outcome == outcomeErrorOpen {
		rec["degraded"] = true
	}

	if revision != "" {
		if rec["first_revision"] == nil {
			rec["first_revision"] = revision
		} else if rec["first_revision"] != revision {
			rec["revision_changed"] = true
		}

		rec["last_revision"] = revision
	}

	if len(tags) > 0 {
		grouped, _ := policy["audit_tags"].(map[string]map[string]string)
		if grouped == nil {
			grouped = map[string]map[string]string{}
			policy["audit_tags"] = grouped
		}

		key := p.key()

		merged := maps.Clone(grouped[key])
		if merged == nil {
			merged = map[string]string{}
		}

		for key, value := range tags {
			merged[key] = value
		}

		grouped[key] = merged
	}
}
func (p *policyHook) failure(ic *proxy.IngressContext) error {
	p.metrics.Errors.Add(1)

	if p.item.FailMode == state.FailOpen {
		p.audit(ic, outcomeErrorOpen, "", nil)
		return nil
	}

	p.audit(ic, "error_close", "", nil)

	return policyFailure(503, "policy_service_unavailable", "policy service unavailable")
}
func policyFailure(status int, code, message string) *proxy.HTTPError {
	return &proxy.HTTPError{Status: status, Code: code, Message: message, Terminal: true}
}

type applyPolicy func(map[string]json.RawMessage) error

func (p *policyHook) decide(ic *proxy.IngressContext, data Request, stream bool, apply applyPolicy) error {
	ic.AuditRequired = true
	data.APIVersion, data.Stage, data.RequestID, data.PolicyID = "v1", p.stage, ic.ID, p.id
	data.Timestamp, data.Principal = time.Now().UTC(), nil
	data.Route = RouteInfo{
		Key: ic.RouteKey, Workspace: ic.Workspace, EndpointType: ic.EndpointType,
		EndpointName: ic.EndpointName, WireProtocol: ic.Wire, Stream: stream,
	}
	headers := make(http.Header)

	for _, k := range p.item.ForwardHeaders {
		if HeaderAllowed(k, p.item.ForwardHeaders) {
			if vs := ic.Request.Header.Values(k); len(vs) > 0 {
				headers[http.CanonicalHeaderKey(k)] = vs
			}
		}
	}

	data.Headers = headers

	p.metrics.Requests.Add(1)

	if p.initErr != nil {
		return p.failure(ic)
	}
	var tags map[string]string

	res, err := p.client.Do(ic.Request.Context(), data, func(res Response) error {
		var err error
		tags, err = p.applyDecision(ic, res, apply)

		return err
	})
	if err != nil {
		if cause := ic.Request.Context().Err(); cause != nil {
			return cause
		}

		return p.failure(ic)
	}

	p.audit(ic, res.Decision, res.PolicyRevision, tags)

	if res.Decision == DecisionDeny {
		return policyFailure(res.Deny.HTTPStatus, res.Deny.Code, res.Deny.Message)
	}

	return nil
}

func (p *policyHook) applyDecision(ic *proxy.IngressContext, res Response, apply applyPolicy) (map[string]string, error) {
	mut := res.Mutations
	if res.Decision == DecisionDeny {
		if raw := mut["audit_tags"]; raw != nil && slices.Contains(p.item.AllowMutations, "audit_tags") {
			return p.denyAuditTags(ic, raw), nil
		}

		return nil, nil
	}

	for k := range mut {
		if !p.item.SupportsMutation(p.stage, k) || !slices.Contains(p.item.AllowMutations, k) {
			return nil, ErrUnavailable
		}
	}

	tags, err := p.auditTags(ic, mut["audit_tags"])
	if err != nil {
		return nil, err
	}

	var edits map[string]string
	if raw, ok := mut["set_headers"]; ok {
		if err := json.Unmarshal(raw, &edits); err != nil || edits == nil {
			return nil, ErrUnavailable
		}

		for k, v := range edits {
			if !HeaderAllowed(k, p.item.WriteHeaders) || !httpguts.ValidHeaderFieldValue(v) {
				return nil, ErrUnavailable
			}
		}
	}

	if apply != nil && res.Decision == "allow" {
		if err := apply(mut); err != nil {
			return nil, err
		}
	}

	for k, v := range edits {
		ic.Request.Header.Set(k, v)
	}

	return tags, nil
}

func (p *policyHook) denyAuditTags(ic *proxy.IngressContext, raw json.RawMessage) map[string]string {
	tags, err := p.selectAuditTags(raw, false)
	if err != nil {
		return nil
	}

	policy, _ := ic.AuditAI["policy"].(proxy.Record)
	grouped, _ := policy["audit_tags"].(map[string]map[string]string)

	key := p.key()

	merged := maps.Clone(grouped[key])
	if merged == nil {
		merged = map[string]string{}
	}

	size := 0

	for id, old := range grouped {
		if id == key {
			continue
		}

		for k, v := range old {
			size += len(k) + len(v)
		}
	}

	for k, v := range merged {
		size += len(k) + len(v)
	}

	kept := make(map[string]string)

	for _, key := range slices.Sorted(maps.Keys(tags)) {
		value := tags[key]
		old, exists := merged[key]
		candidateSize := size

		if exists {
			candidateSize += len(key) + len(value) - len(key) - len(old)
		} else {
			if len(merged) >= state.MaxAuditTagKeys {
				continue
			}

			candidateSize += len(key) + len(value)
		}

		if candidateSize > 8192 {
			continue
		}

		merged[key] = value
		size = candidateSize
		kept[key] = value
	}

	return kept
}

func (p *policyHook) auditTags(ic *proxy.IngressContext, raw json.RawMessage) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}

	tags, err := p.selectAuditTags(raw, true)
	if err != nil {
		return nil, err
	}

	if len(tags) > 0 {
		size := 0

		policy, _ := ic.AuditAI["policy"].(proxy.Record)
		grouped, _ := policy["audit_tags"].(map[string]map[string]string)
		key := p.key()
		merged := maps.Clone(grouped[key])

		if merged == nil {
			merged = map[string]string{}
		}

		for key, value := range tags {
			merged[key] = value
		}

		if len(merged) > state.MaxAuditTagKeys {
			return nil, ErrUnavailable
		}

		for id, old := range grouped {
			if id == key {
				continue
			}

			for k, v := range old {
				size += len(k) + len(v)
			}
		}

		for k, v := range merged {
			size += len(k) + len(v)
		}

		if size > 8192 {
			return nil, ErrUnavailable
		}
	}

	return tags, nil
}

func (p *policyHook) selectAuditTags(raw json.RawMessage, strict bool) (map[string]string, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, ErrUnavailable
	}

	tags := make(map[string]string)

	for _, key := range slices.Sorted(maps.Keys(values)) {
		if p.item.AllowedAuditTagKeys != nil && !slices.Contains(p.item.AllowedAuditTagKeys, key) {
			continue
		}

		var value string
		valid := json.Unmarshal(values[key], &value) == nil && state.ValidateAuditTagKey(key) == nil &&
			len(value) <= 128 && httpguts.ValidHeaderFieldValue(value)

		if !valid {
			if strict {
				return nil, ErrUnavailable
			}

			continue
		}

		if len(tags) >= state.MaxAuditTagKeys {
			if strict {
				return nil, ErrUnavailable
			}

			continue
		}

		tags[key] = value
	}

	return tags, nil
}

type ingressCallout struct{ *policyHook }

func (p ingressCallout) OnIngress(ic *proxy.IngressContext) error {
	suffix := ic.PathSuffix

	return p.decide(ic, Request{IngressPayload: &IngressPayload{
		Method: ic.Request.Method, PathSuffix: suffix,
		ContentType: ic.Request.Header.Get("Content-Type"), ContentLength: ic.Request.ContentLength,
	}}, false, nil)
}

type requestCallouts []*policyHook

func (chain requestCallouts) OnRequest(rc *proxy.RequestContext) error {
	// Keep the projection local to the request stage, even for long-lived streams.
	var projection conversationProjection

	for _, p := range chain {
		if err := p.onRequest(rc, &projection); err != nil {
			return err
		}
	}

	return nil
}

func (p *policyHook) onRequest(rc *proxy.RequestContext, projection *conversationProjection) error {
	data := Request{Model: rc.Model}
	var view *conversationView

	if p.item.Input == state.InputConversation {
		if rc.Wire.Path() == "" || rc.Envelope.Fields == nil {
			return policyFailure(415, "unsupported_media_type", "conversation input requires a conversational JSON request")
		}
		var err error

		view, err = projection.get(rc.Envelope, rc.Wire, p.item)
		if err != nil {
			if e, ok := err.(*proxy.HTTPError); ok && e.Status == 413 {
				p.audit(&rc.IngressContext, "error_close", "", nil)
			}

			return err
		}

		rc.PromptInspected = true
		data.RequestPayload = &RequestPayload{Messages: view.messages, MediaParts: view.media, Truncated: view.truncated}
	}

	return p.decide(&rc.IngressContext, data, rc.Envelope.Stream, func(mut map[string]json.RawMessage) error {
		if mut["model"] == nil && mut["messages"] == nil && mut["system_prompt_prefix"] == nil {
			return nil
		}

		if rc.Envelope.Fields == nil {
			return ErrUnavailable
		}

		fields := maps.Clone(rc.Envelope.Fields)
		modelChanged := false

		if raw := mut["model"]; raw != nil {
			var model string
			if json.Unmarshal(raw, &model) != nil || !proxy.ValidModel(model) {
				return ErrUnavailable
			}

			modelChanged = model != rc.Model
			if modelChanged {
				fields["model"] = raw
			}
		}

		updates := map[string]json.RawMessage{}

		if mut["messages"] != nil || mut["system_prompt_prefix"] != nil {
			if view == nil || view.truncated && mut["messages"] != nil {
				return ErrUnavailable
			}

			if err := view.edit(updates, rc.Wire, mut); err != nil {
				return err
			}
		}

		if len(updates) == 0 && !modelChanged {
			return nil
		}

		maps.Copy(fields, updates)

		projection.view = nil

		return rc.RewriteRequest(fields)
	})
}

type responseCallout struct{ *policyHook }

func (p *policyHook) inspects(kind string) bool {
	if kind == blockRefusal {
		kind = blockText
	}

	if len(p.item.InspectBlocks) == 0 {
		return kind == blockText
	}

	return slices.Contains(p.item.InspectBlocks, kind)
}

type replacement struct {
	ID   *int    `json:"id"`
	Text *string `json:"text"`
}

func (p responseCallout) OnCanonicalResponse(rc *proxy.RequestContext, r *protocol.Response) error {
	blocks := []Block{}

	for i, b := range r.Blocks {
		if p.inspects(b.Kind) {
			block := Block{ID: i, Type: b.Kind}

			switch b.Kind {
			case blockText, "thinking", blockRefusal:
				block.Text = b.Text
			case blockToolUse:
				block.Name, block.Arguments = b.Name, string(b.Data)
			}

			blocks = append(blocks, block)
		}
	}

	data := Request{Model: rc.Model, ResponsePayload: &ResponsePayload{
		ResponseModel: r.Model, FinishReason: r.FinishReason, Blocks: blocks,
	}}

	return p.decide(&rc.IngressContext, data, rc.Envelope.Stream, func(mut map[string]json.RawMessage) error {
		raw := mut[blockText]
		if raw == nil {
			return nil
		}

		var edits []replacement
		if err := json.Unmarshal(raw, &edits); err != nil || edits == nil {
			return ErrUnavailable
		}

		seen := make(map[int]bool)
		for _, e := range edits {
			if e.ID == nil || e.Text == nil || *e.ID < 0 || *e.ID >= len(r.Blocks) || seen[*e.ID] {
				return ErrUnavailable
			}

			kind := r.Blocks[*e.ID].Kind
			if !p.inspects(kind) || kind != blockText && kind != blockRefusal {
				return ErrUnavailable
			}

			seen[*e.ID] = true
		}

		for _, e := range edits {
			r.Blocks[*e.ID].Text = *e.Text
		}

		return nil
	})
}
