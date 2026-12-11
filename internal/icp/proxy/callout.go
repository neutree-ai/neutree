package proxy

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/callout"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"golang.org/x/net/http/httpguts"
)

type policyHook struct {
	rc        *RequestContext
	client    *callout.Client
	initErr   error
	id, stage string
	item      state.PolicyItem
	metrics   *CalloutMetrics
}
type CalloutMetrics struct{ Requests, Errors *atomic.Uint64 }

func NewCalloutPlugins(cfg *state.ConfigSnapshot, runtime *callout.Runtime, rc *RequestContext, m *CalloutMetrics) []Plugin {
	var plugins []Plugin
	var budget streamBudget
	for _, scope := range []string{"global", "workspace:" + rc.Workspace, "route:" + rc.RouteKey} {
		chain := cfg.Policies[scope]
		for _, stage := range state.PolicyStages() {
			for _, item := range chain.Stage(stage) {
				if (stage == "response" || stage == "response_stream") && (rc.Wire.Path() == "" || rc.Request.Method != http.MethodPost) {
					continue
				}
				id := scope + "/" + item.ID
				// Keep a stage adapter on invalid deployment configuration so fail_mode is
				// applied and audited at that stage. An absent client can never dial.
				client, initErr := runtime.Client(id, item)
				h := &policyHook{rc: rc, client: client, initErr: initErr, id: id, stage: stage, item: item, metrics: m}
				var hook any
				switch stage {
				case "ingress":
					hook = ingressCallout{h}
				case "request":
					hook = requestCallout{h}
				case "response":
					hook = responseCallout{h}
				case "response_stream":
					hook = newStreamCallout(h, &budget)
				}
				plugins = append(plugins, func(*RequestContext) any { return hook })
			}
		}
	}
	return plugins
}
func (p *policyHook) audit(outcome, revision string, tags map[string]string) {
	rc := p.rc
	if rc.Policy == nil {
		rc.Policy = Record{}
	}
	key := p.id + "#" + p.stage
	rec, _ := rc.Policy[key].(Record)
	if rec == nil {
		rec = Record{"policy_id": p.id, "stage": p.stage}
		rc.Policy[key] = rec
	}
	rec["outcome"] = outcome
	if outcome == "error_open" {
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
		grouped, _ := rc.Policy["audit_tags"].(map[string]map[string]string)
		if grouped == nil {
			grouped = map[string]map[string]string{}
			rc.Policy["audit_tags"] = grouped
		}
		grouped[p.id] = tags
	}
}
func (p *policyHook) failure() error {
	p.metrics.Errors.Add(1)
	if p.item.FailMode == "open" {
		p.audit("error_open", "", nil)
		return nil
	}
	p.audit("error_close", "", nil)
	return policyFailure(503, "policy_service_unavailable", "policy service unavailable")
}
func policyFailure(status int, code, message string) *HTTPError {
	return &HTTPError{Status: status, Code: code, Message: message, policy: true}
}

type applyPolicy func(map[string]json.RawMessage) error

func (p *policyHook) decide(data callout.Request, apply applyPolicy) error {
	rc := p.rc
	rc.CalloutHit = true
	data["api_version"], data["stage"], data["request_id"], data["policy_id"] = "v1", p.stage, rc.ID, p.id
	data["timestamp"], data["principal"] = time.Now().UTC(), nil
	data["route"] = Record{"key": rc.RouteKey, "workspace": rc.Workspace, "endpoint_type": rc.EndpointType, "endpoint_name": rc.EndpointName, "wire_protocol": rc.Wire, "stream": rc.Envelope.Stream}
	headers := make(http.Header)
	for _, k := range p.item.ForwardHeaders {
		if callout.HeaderAllowed(k, p.item.ForwardHeaders) {
			if vs := rc.Request.Header.Values(k); len(vs) > 0 {
				headers[k] = vs
			}
		}
	}
	data["headers"] = headers
	p.metrics.Requests.Add(1)
	if p.initErr != nil {
		return p.failure()
	}
	var tags map[string]string
	res, err := p.client.Do(rc.Request.Context(), data, func(res callout.Response) error {
		mut := res.Mutations
		for k := range mut {
			if !slices.Contains(p.item.AllowMutations, k) || res.Decision == "deny" && k != "audit_tags" {
				return callout.ErrUnavailable
			}
			switch k {
			case "audit_tags":
				if err := json.Unmarshal(mut[k], &tags); err != nil || tags == nil || len(tags) > 8 {
					return callout.ErrUnavailable
				}
				for key, value := range tags {
					if key == "" || len(key) > 32 || len(value) > 128 || !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) {
						return callout.ErrUnavailable
					}
					if p.item.AllowedAuditTagKeys != nil && !slices.Contains(p.item.AllowedAuditTagKeys, key) {
						delete(tags, key)
					}
				}
			case "set_headers":
				if p.stage != "ingress" && p.stage != "request" {
					return callout.ErrUnavailable
				}
			case "model", "system_prompt_prefix", "messages":
				if p.stage != "request" {
					return callout.ErrUnavailable
				}
			case "text":
				if p.stage != "response" && p.stage != "response_stream" {
					return callout.ErrUnavailable
				}
			default:
				return callout.ErrUnavailable
			}
		}
		var edits map[string]string
		if raw, ok := mut["set_headers"]; ok {
			if err := json.Unmarshal(raw, &edits); err != nil || edits == nil {
				return callout.ErrUnavailable
			}
			for k, v := range edits {
				if !callout.HeaderAllowed(k, p.item.WriteHeaders) || !httpguts.ValidHeaderFieldValue(v) {
					return callout.ErrUnavailable
				}
			}
		}
		if len(tags) > 0 {
			size := 0
			grouped, _ := rc.Policy["audit_tags"].(map[string]map[string]string)
			for id, old := range grouped {
				if id == p.id {
					continue
				}
				for k, v := range old {
					size += len(k) + len(v)
				}
			}
			for k, v := range tags {
				size += len(k) + len(v)
			}
			if size > 8192 {
				return callout.ErrUnavailable
			}
		}
		if apply != nil && res.Decision == "allow" {
			if err := apply(mut); err != nil {
				return err
			}
		}
		for k, v := range edits {
			rc.Request.Header.Set(k, v)
		}
		return nil
	})
	if err != nil {
		if cause := rc.Request.Context().Err(); cause != nil {
			return cause
		}
		return p.failure()
	}
	p.audit(res.Decision, res.PolicyRevision, tags)
	if res.Decision == "deny" {
		return policyFailure(res.Deny.HTTPStatus, res.Deny.Code, res.Deny.Message)
	}
	return nil
}

type ingressCallout struct{ *policyHook }

func (p ingressCallout) OnIngress(rc *RequestContext) error {
	suffix, _, _, _ := requestRoute(Front, rc.Request.URL.EscapedPath())
	return p.decide(callout.Request{"method": rc.Request.Method, "path_suffix": suffix, "content_type": rc.Request.Header.Get("Content-Type"), "content_length": rc.Request.ContentLength}, nil)
}

type requestCallout struct{ *policyHook }

func (p requestCallout) OnRequest(rc *RequestContext) error {
	data := callout.Request{"model": rc.Model}
	var view *conversationView
	if p.item.Input == "conversation" {
		if rc.Wire.Path() == "" || rc.Envelope.Fields == nil {
			return policyFailure(415, "unsupported_media_type", "conversation input requires a conversational JSON request")
		}
		var err error
		view, err = projectConversation(rc.Envelope, rc.Wire, p.item)
		if err != nil {
			return err
		}
		data["messages"], data["media_parts"], data["truncated"] = view.messages, view.media, view.truncated
	}
	return p.decide(data, func(mut map[string]json.RawMessage) error {
		if mut["model"] == nil && mut["messages"] == nil && mut["system_prompt_prefix"] == nil {
			return nil
		}
		if rc.Wire.Path() == "" || rc.Envelope.Fields == nil {
			return callout.ErrUnavailable
		}
		fields := maps.Clone(rc.Envelope.Fields)
		if raw := mut["model"]; raw != nil {
			var model string
			if json.Unmarshal(raw, &model) != nil || !validModel(model) {
				return callout.ErrUnavailable
			}
			fields["model"] = raw
		}
		if mut["messages"] != nil || mut["system_prompt_prefix"] != nil {
			if view == nil || view.truncated {
				return callout.ErrUnavailable
			}
			if err := view.edit(fields, rc.Wire, mut); err != nil {
				return err
			}
		}
		return rc.rewrite(fields)
	})
}

type responseCallout struct{ *policyHook }

func (p *policyHook) inspects(kind string) bool {
	if kind == "refusal" {
		kind = "text"
	}
	if len(p.item.InspectBlocks) == 0 {
		return kind == "text"
	}
	return slices.Contains(p.item.InspectBlocks, kind)
}

type replacement struct {
	ID   *int    `json:"id"`
	Text *string `json:"text"`
}

func (p responseCallout) OnCanonicalResponse(r *protocol.Response) error {
	blocks := []Record{}
	for i, b := range r.Blocks {
		if p.inspects(b.Kind) {
			block := Record{"id": i, "type": b.Kind}
			switch b.Kind {
			case "text", "thinking", "refusal":
				block["text"] = b.Text
			case "tool_use":
				block["name"], block["arguments"] = b.Name, string(b.Data)
			}
			blocks = append(blocks, block)
		}
	}
	return p.decide(callout.Request{"model": p.rc.Model, "response_model": r.Model, "finish_reason": r.FinishReason, "blocks": blocks}, func(mut map[string]json.RawMessage) error {
		raw := mut["text"]
		if raw == nil {
			return nil
		}
		var edits []replacement
		if err := json.Unmarshal(raw, &edits); err != nil || edits == nil {
			return callout.ErrUnavailable
		}
		seen := make(map[int]bool)
		for _, e := range edits {
			if e.ID == nil || e.Text == nil || *e.ID < 0 || *e.ID >= len(r.Blocks) || seen[*e.ID] {
				return callout.ErrUnavailable
			}
			kind := r.Blocks[*e.ID].Kind
			if !p.inspects(kind) || kind != "text" && kind != "refusal" {
				return callout.ErrUnavailable
			}
			seen[*e.ID] = true
		}
		for _, e := range edits {
			r.Blocks[*e.ID].Text = *e.Text
		}
		return nil
	})
}
