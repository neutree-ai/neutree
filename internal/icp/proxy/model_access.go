package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

// Resolve against the same snapshot that will route the request. Only the
// policy survives credential scrubbing; attempt retries reuse that identity.
type modelAccessPlugin struct {
	workspace string
	route     state.Route
	listPath  string
}

func directCredential(r *http.Request) string {
	if key := r.Header.Get("X-Api-Key"); key != "" {
		return key
	}

	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
		return parts[1]
	}

	if key := r.Header.Get("Kong_Apikey"); key != "" {
		return key
	}

	if key := r.Header.Get("Kong-Apikey"); key != "" {
		return key
	}

	return r.URL.Query().Get("kong_apikey")
}

const anthropicModelsPath = "/anthropic/v1/models"

func (s *Server) bindModelAccess(x *exchange, routeKey, suffix string) {
	if s.Options.Mode != Front || s.Options.BackendMode != backendDirect {
		return
	}

	r := x.Request
	x.APIKey = x.Config.LookupAPIKey(directCredential(r))
	r.Header.Del("Authorization")
	r.Header.Del("X-Api-Key")

	path, _ := strings.CutPrefix(r.URL.EscapedPath(), "/workspace/")
	ws, _, _ := strings.Cut(path, "/")
	workspace, _ := url.PathUnescape(ws)
	p := &modelAccessPlugin{route: x.Config.Routes[routeKey], workspace: workspace}

	if r.Method == http.MethodGet {
		switch list := strings.TrimSuffix(suffix, "/"); list {
		case modelsPath, anthropicModelsPath:
			p.listPath = list
		}
	}

	x.access = p
	x.hooks = append(x.hooks, p, &quotaPlugin{admission: &s.admission, store: s.Store, route: p.route})
}

func (p *modelAccessPlugin) OnIngress(rc *RequestContext) error {
	key := rc.APIKey
	if key == nil {
		return &HTTPError{Status: 401, Code: "unauthorized", Message: "Invalid or missing API key"}
	}

	rc.Consumer = key.ID

	if key.Disabled {
		return &HTTPError{Status: 403, Code: "key_disabled", Message: "This API key is disabled"}
	}

	if !key.CanInvoke || key.Workspace == "" || key.Workspace != p.workspace || (p.route.Workspace != "" && p.route.Workspace != key.Workspace) {
		return &HTTPError{Status: 403, Code: "forbidden", Message: "Access to this endpoint is forbidden"}
	}

	return nil
}

func (p *modelAccessPlugin) OnRequest(rc *RequestContext) error {
	if p.listPath == "" && !permitsModel(rc.APIKey, p.route, rc.Model) {
		return &HTTPError{Status: 403, Code: "model_not_permitted", Message: "Model not permitted for this API key"}
	}

	return nil
}

func permitsModel(key *state.APIKey, route state.Route, model string) bool {
	if model != "" && slices.Contains(key.DeniedModels, model) {
		return false
	}

	return key.AllowedModels == nil || model != "" && slices.ContainsFunc(key.AllowedModels, func(rule state.AllowedModel) bool {
		return rule.Model == model && (rule.Type == "" || rule.Type == route.EndpointType) && (rule.EndpointName == "" || rule.EndpointName == route.EndpointName)
	})
}

// Keep provider-specific metadata and unknown JSON numbers intact when rewriting an IE list.
func (p *modelAccessPlugin) filterList(resp *http.Response, reader io.Reader, key *state.APIKey) ([]byte, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("incomplete upstream model list")
	}

	body, err := readBounded(reader, 16<<20)
	if err != nil {
		return nil, err
	}

	resp.Header.Del("Content-Length")
	resp.Header.Del("ETag")
	resp.Header.Set("Cache-Control", "private, no-store")
	resp.Header.Set("Content-Type", jsonMediaType)

	var page map[string]json.RawMessage

	var entries []json.RawMessage
	if json.Unmarshal(body, &page) != nil || json.Unmarshal(page["data"], &entries) != nil || entries == nil {
		return nil, errors.New("invalid upstream model list")
	}

	visible := entries[:0]
	var first, last string

	for _, entry := range entries {
		var model struct{ ID string }
		if json.Unmarshal(entry, &model) != nil || model.ID == "" || !permitsModel(key, p.route, model.ID) {
			continue
		}

		if len(visible) == 0 {
			first = model.ID
		}

		last = model.ID

		visible = append(visible, entry)
	}

	page["data"], _ = json.Marshal(visible)
	if p.listPath == anthropicModelsPath || page["has_more"] != nil || page["first_id"] != nil || page["last_id"] != nil {
		delete(page, "first_id")
		delete(page, "last_id")

		if len(visible) > 0 {
			page["first_id"], _ = json.Marshal(first)
			page["last_id"], _ = json.Marshal(last)
		}
	}

	return json.Marshal(page)
}
