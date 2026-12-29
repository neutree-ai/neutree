package gatewaypolicies

import (
	"encoding/json"
	"time"

	"github.com/neutree-ai/neutree/internal/gatewaypolicy"
)

type policyMetadata struct {
	gatewaypolicy.Scope
	ID        int64     `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type GatewayPolicy struct {
	policyMetadata
	Chain apiChain[intentItem] `json:"chain"`
}

type storedGatewayPolicy struct {
	policyMetadata
	Chain json.RawMessage `json:"chain"`
}

func (p storedGatewayPolicy) decode() (GatewayPolicy, error) {
	var chain apiChain[intentItem]
	if err := json.Unmarshal(p.Chain, &chain); err != nil {
		return GatewayPolicy{}, err
	}

	return GatewayPolicy{policyMetadata: p.policyMetadata, Chain: chain}, nil
}

type inputItem = intentItem

type credentialItem struct {
	Builtin    string `json:"builtin,omitempty"`
	ID         string `json:"id"`
	URL        string `json:"url,omitempty"`
	Credential string `json:"credential,omitempty"`
}

func (p storedGatewayPolicy) decodeCredentials() (apiChain[intentItem], bool) {
	var stored apiChain[credentialItem]
	if err := json.Unmarshal(p.Chain, &stored); err != nil {
		return apiChain[intentItem]{}, false
	}

	convert := func(items []credentialItem) []intentItem {
		out := make([]intentItem, len(items))
		for index, item := range items {
			out[index] = intentItem{Builtin: item.Builtin, ID: item.ID, URL: item.URL, Credential: item.Credential}
		}
		return out
	}

	return apiChain[intentItem]{
		Ingress: convert(stored.Ingress), Request: convert(stored.Request),
		Response: convert(stored.Response), ResponseStream: convert(stored.ResponseStream),
	}, true
}

type policyResponse struct {
	policyMetadata
	Chain apiChain[outputItem] `json:"chain"`
}

func conflictingCredentials(c apiChain[intentItem]) bool {
	for _, items := range [][]intentItem{c.Ingress, c.Request, c.Response, c.ResponseStream} {
		for _, item := range items {
			if item.Builtin == "" && item.ClearCredential && item.Credential != "" {
				return true
			}
		}
	}

	return false
}

// Credentials follow an external item across reorders, but never across stages or URLs.
//
//nolint:wsl
func mergeCredentials(next apiChain[intentItem], previous apiChain[intentItem]) apiChain[intentItem] {
	merge := func(items, old []intentItem) []intentItem {
		out := make([]intentItem, len(items))
		for index, item := range items {
			out[index] = item

			if item.Builtin != "" || item.ClearCredential || item.Credential != "" {
				out[index].ClearCredential = false
				continue
			}
			for _, stored := range old {
				if stored.Builtin == "" && stored.ID == item.ID && stored.URL == item.URL {
					out[index].Credential = stored.Credential
					break
				}
			}
		}
		return out
	}
	return apiChain[intentItem]{
		Ingress: merge(next.Ingress, previous.Ingress), Request: merge(next.Request, previous.Request),
		Response: merge(next.Response, previous.Response), ResponseStream: merge(next.ResponseStream, previous.ResponseStream),
	}
}

//nolint:wsl
func redact(p GatewayPolicy) policyResponse {
	mask := func(items []intentItem) []outputItem {
		out := make([]outputItem, len(items))
		for index, item := range items {
			out[index] = outputItem(item)

			out[index].HasCredential = item.Builtin == "" && item.Credential != ""
			out[index].Credential = ""
			out[index].ClearCredential = false
		}
		return out
	}
	return policyResponse{
		policyMetadata: p.policyMetadata,
		Chain: apiChain[outputItem]{
			Ingress: mask(normalizeEmpty(p.Chain.Ingress)), Request: mask(normalizeEmpty(p.Chain.Request)),
			Response: mask(normalizeEmpty(p.Chain.Response)), ResponseStream: mask(normalizeEmpty(p.Chain.ResponseStream)),
		},
	}
}
