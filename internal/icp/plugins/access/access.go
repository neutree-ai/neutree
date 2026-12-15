// Package access enforces API key permissions for direct inference requests.
package access

import "github.com/neutree-ai/neutree/internal/icp/proxy"

type modelACL struct{}
type access struct{ modelACL }

// Factory checks the caller at ingress and the requested model before callouts.
func Factory() proxy.Plugin {
	return func(*proxy.RequestContext) any { return access{} }
}

// FinalModel checks the virtual model after all request rewrites.
func FinalModel() proxy.Plugin {
	return func(*proxy.RequestContext) any { return modelACL{} }
}

func (access) OnIngress(rc *proxy.RequestContext) error {
	key := rc.APIKey
	if key == nil {
		return &proxy.HTTPError{Status: 401, Code: "unauthorized", Message: "Invalid or missing API key"}
	}

	rc.Consumer = key.ID

	if key.Disabled {
		return &proxy.HTTPError{Status: 403, Code: "key_disabled", Message: "This API key is disabled"}
	}

	route, known := rc.Config.Routes[rc.RouteKey]
	if !key.CanInvoke || key.Workspace == "" ||
		(rc.RouteKey != "" && key.Workspace != rc.Workspace) ||
		(route.Workspace != "" && route.Workspace != key.Workspace) {
		return &proxy.HTTPError{Status: 403, Code: "forbidden", Message: "Access to this endpoint is forbidden"}
	}

	if !known || rc.RouteKey == "" {
		return &proxy.HTTPError{Status: 404, Code: "not_found", Message: "unknown inference route"}
	}

	return nil
}

func (modelACL) OnRequest(rc *proxy.RequestContext) error {
	if !rc.IsDirectModelList() && !rc.APIKey.PermitsModel(rc.Config.Routes[rc.RouteKey], rc.Model) {
		return &proxy.HTTPError{Status: 403, Code: "model_not_permitted", Message: "Model not permitted for this API key"}
	}

	return nil
}
