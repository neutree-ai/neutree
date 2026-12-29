// Package gatewaypolicy shares policy identity and removal between the API and controllers.
package gatewaypolicy

import (
	"fmt"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	Global           = "global"
	Workspace        = "workspace"
	Route            = "route"
	Endpoint         = "endpoint"
	ExternalEndpoint = "external-endpoint"
)

type Scope struct {
	ScopeType  string `json:"scope_type" form:"scope_type"`
	Workspace  string `json:"workspace,omitempty" form:"workspace"`
	TargetKind string `json:"target_kind,omitempty" form:"target_kind"`
	TargetName string `json:"target_name,omitempty" form:"target_name"`
}

func (s Scope) Validate() error {
	switch s.ScopeType {
	case Global:
		if s.Workspace != "" {
			return fmt.Errorf("global policy cannot specify a workspace")
		}
	case Workspace, Route:
		if err := v1.ValidateResourceName(Workspace, s.Workspace); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid scope_type")
	}

	if s.ScopeType == Route {
		if s.TargetKind != Endpoint && s.TargetKind != ExternalEndpoint {
			return fmt.Errorf("invalid target_kind")
		}

		return v1.ValidateResourceName(s.TargetKind, s.TargetName)
	}

	if s.TargetKind != "" || s.TargetName != "" {
		return fmt.Errorf("only route policies can specify a target")
	}

	return nil
}

func (s Scope) Key() string {
	switch s.ScopeType {
	case Global:
		return state.PolicyScopeGlobal
	case Workspace:
		return state.PolicyScopeWorkspace + s.Workspace
	default:
		return state.PolicyScopeRoute + "/workspace/" + s.Workspace + "/" + s.TargetKind + "/" + s.TargetName
	}
}

// PostgREST needs all named arguments, including SQL NULLs for unused scope fields.
func (s Scope) Params() map[string]any {
	params := map[string]any{"p_scope_type": s.ScopeType, "p_scope_key": s.Key(),
		"p_workspace": nil, "p_target_kind": nil, "p_target_name": nil}

	if s.ScopeType != Global {
		params["p_workspace"] = s.Workspace
	}

	if s.ScopeType == Route {
		params["p_target_kind"] = s.TargetKind
		params["p_target_name"] = s.TargetName
	}

	return params
}

func (s Scope) Delete(store storage.Storage) error {
	return store.CallDatabaseFunction("delete_gateway_policy", s.Params(), nil)
}

func DeleteWorkspace(store storage.Storage, workspace string) error {
	return store.CallDatabaseFunction("delete_workspace_gateway_policies", map[string]any{
		"p_workspace": workspace,
	}, nil)
}
