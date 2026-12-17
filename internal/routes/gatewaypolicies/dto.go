package gatewaypolicies

import (
	"time"

	"github.com/neutree-ai/neutree/internal/gatewaypolicy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type policyMetadata struct {
	gatewaypolicy.Scope
	ID        int64     `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type GatewayPolicy struct {
	policyMetadata
	Chain state.PolicyChain `json:"chain"`
}

type policyResponse struct {
	policyMetadata
	Chain apiChain[outputItem] `json:"chain"`
}

type inputItem struct {
	state.PolicyItem
	ClearCredential bool `json:"clear_credential,omitempty"`
}

type outputItem struct {
	state.PolicyItem
	HasCredential bool `json:"has_credential,omitempty"`
}

type apiChain[T any] struct {
	Ingress        []T `json:"ingress,omitempty"`
	Request        []T `json:"request,omitempty"`
	Response       []T `json:"response,omitempty"`
	ResponseStream []T `json:"response_stream,omitempty"`
}

func conflictingCredentials(c apiChain[inputItem]) bool {
	for _, items := range [][]inputItem{c.Ingress, c.Request, c.Response, c.ResponseStream} {
		for _, item := range items {
			if item.ClearCredential && item.Credential != "" {
				return true
			}
		}
	}

	return false
}

// Credentials follow an item across reorders, but never across stages or URLs.
func mergeCredentials(next apiChain[inputItem], previous state.PolicyChain) state.PolicyChain {
	merge := func(items []inputItem, old []state.PolicyItem) []state.PolicyItem {
		out := make([]state.PolicyItem, len(items))

		for i, item := range items {
			out[i] = item.PolicyItem

			if item.ClearCredential || item.Credential != "" {
				continue
			}

			for _, stored := range old {
				if stored.ID == item.ID && stored.URL == item.URL {
					out[i].Credential = stored.Credential

					break
				}
			}
		}

		return out
	}

	return state.PolicyChain{
		Ingress:        merge(next.Ingress, previous.Ingress),
		Request:        merge(next.Request, previous.Request),
		Response:       merge(next.Response, previous.Response),
		ResponseStream: merge(next.ResponseStream, previous.ResponseStream),
	}
}

func redact(p GatewayPolicy) policyResponse {
	mask := func(items []state.PolicyItem) []outputItem {
		out := make([]outputItem, len(items))

		for i, item := range items {
			out[i].HasCredential = item.Credential != ""
			item.Credential = ""
			out[i].PolicyItem = item
		}

		return out
	}

	return policyResponse{
		policyMetadata: p.policyMetadata,
		Chain: apiChain[outputItem]{
			Ingress:        mask(p.Chain.Ingress),
			Request:        mask(p.Chain.Request),
			Response:       mask(p.Chain.Response),
			ResponseStream: mask(p.Chain.ResponseStream),
		},
	}
}
