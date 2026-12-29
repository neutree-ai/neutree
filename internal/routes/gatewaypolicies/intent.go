package gatewaypolicies

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

const defaultFailModeClose = "close"

type intentItem struct {
	ID                  string          `json:"id"`
	URL                 string          `json:"url,omitempty"`
	Credential          string          `json:"credential,omitempty"`
	CredentialHeader    string          `json:"credential_header,omitempty"`
	RequiredRevision    string          `json:"required_revision,omitempty"`
	RequiresPrincipal   bool            `json:"requires_principal,omitempty"`
	Input               string          `json:"input,omitempty"`
	InspectBlocks       []string        `json:"inspect_blocks,omitempty"`
	FailMode            string          `json:"fail_mode,omitempty"`
	TimeoutMS           int             `json:"timeout_ms,omitempty"`
	MaxInflight         int             `json:"max_inflight,omitempty"`
	MaxRequestBytes     int             `json:"max_request_bytes,omitempty"`
	OnOversize          string          `json:"on_oversize,omitempty"`
	ForwardHeaders      []string        `json:"forward_headers,omitempty"`
	WriteHeaders        []string        `json:"write_headers,omitempty"`
	AllowMutations      []string        `json:"allow_mutations,omitempty"`
	AllowedAuditTagKeys []string        `json:"allowed_audit_tag_keys,omitempty"`
	WindowBytes         int             `json:"window_bytes,omitempty"`
	HoldbackBytes       int             `json:"holdback_bytes,omitempty"`
	ContextTailBytes    int             `json:"context_tail_bytes,omitempty"`
	WindowMaxWaitMS     int             `json:"window_max_wait_ms,omitempty"`
	MaxBufferBytes      int             `json:"max_buffer_bytes,omitempty"`
	Params              json.RawMessage `json:"params,omitempty"`

	ClearCredential bool `json:"clear_credential,omitempty"`
	HasCredential   bool `json:"has_credential,omitempty"`
}

type outputItem intentItem

//nolint:wsl
func (i *intentItem) UnmarshalJSON(data []byte) error {
	if first := firstJSONByte(data); first != '{' {
		return errors.New("policy item must be a JSON object")
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}

	type plain intentItem
	var value plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if err := ensureDecoderEOF(decoder); err != nil {
		return err
	}
	if fields["has_credential"] != nil {
		return errors.New("has_credential is read-only")
	}
	for key := range fields {
		if strings.ToLower(key) != key || !isASCII(key) {
			return errors.New("policy item field names must be lowercase ASCII")
		}
	}

	*i = intentItem(value)
	if bytes.Equal(bytes.TrimSpace(i.Params), []byte("null")) {
		i.Params = nil
	}

	return nil
}

type apiChain[T any] struct {
	Ingress        []T `json:"ingress"`
	Request        []T `json:"request"`
	Response       []T `json:"response"`
	ResponseStream []T `json:"response_stream"`
}

func (c apiChain[T]) Stage(stage string) []T {
	switch stage {
	case state.StageIngress:
		return c.Ingress
	case state.StageRequest:
		return c.Request
	case state.StageResponse:
		return c.Response
	case state.StageResponseStream:
		return c.ResponseStream
	default:
		return nil
	}
}

//nolint:wsl
func normalizeChain(chain apiChain[intentItem]) (apiChain[intentItem], error) {
	chain.Ingress = normalizeEmpty(chain.Ingress)
	chain.Request = normalizeEmpty(chain.Request)
	chain.Response = normalizeEmpty(chain.Response)
	chain.ResponseStream = normalizeEmpty(chain.ResponseStream)

	for _, stage := range state.PolicyStages() {
		items := chain.Stage(stage)
		seen := map[string]bool{}
		for index := range items {
			item, err := normalizeItem(stage, items[index])
			if err != nil {
				return chain, fmt.Errorf("policy %s item %d: %w", stage, index, err)
			}
			if seen[item.ID] {
				return chain, fmt.Errorf("duplicate policy id %q in %s", item.ID, stage)
			}
			seen[item.ID] = true
			setStage(&chain, stage, index, item)
		}
	}

	if len(chain.Ingress)+len(chain.Request)+len(chain.Response)+len(chain.ResponseStream) == 0 {
		return chain, errors.New("policy chain is empty")
	}

	return chain, nil
}

func normalizeEmpty[T any](items []T) []T {
	if items == nil {
		return []T{}
	}

	return items
}

func setStage(chain *apiChain[intentItem], stage string, index int, item intentItem) {
	switch stage {
	case state.StageIngress:
		chain.Ingress[index] = item
	case state.StageRequest:
		chain.Request[index] = item
	case state.StageResponse:
		chain.Response[index] = item
	case state.StageResponseStream:
		chain.ResponseStream[index] = item
	}
}

func normalizeItem(stage string, item intentItem) (intentItem, error) {
	item.HasCredential = false

	if item.FailMode == "" {
		item.FailMode = defaultFailModeClose
	}

	for _, header := range append(slices.Clone(item.ForwardHeaders), item.WriteHeaders...) {
		if err := state.ValidatePolicyHeaderName(header); err != nil {
			return item, fmt.Errorf("invalid custom callout header %q", header)
		}
	}

	if len(item.WriteHeaders) > 0 && stage != state.StageIngress && stage != state.StageRequest {
		return item, errors.New("write_headers are only valid in ingress or request stage")
	}

	return item, nil
}

//nolint:wsl
func NormalizeAndCompile(scopeKey string, chain apiChain[intentItem]) (apiChain[intentItem], state.PolicyChain, error) {
	normalized, err := normalizeChain(chain)
	if err != nil {
		return apiChain[intentItem]{}, state.PolicyChain{}, err
	}

	compiled := state.PolicyChain{
		Ingress: make([]state.PolicyItem, len(normalized.Ingress)), Request: make([]state.PolicyItem, len(normalized.Request)),
		Response: make([]state.PolicyItem, len(normalized.Response)), ResponseStream: make([]state.PolicyItem, len(normalized.ResponseStream)),
	}
	for _, stage := range state.PolicyStages() {
		for index, item := range normalized.Stage(stage) {
			compiledItem := compileItem(item)
			setCompiledStage(&compiled, stage, index, compiledItem)
		}
	}
	if err := state.ValidatePolicyScope(scopeKey, compiled); err != nil {
		return apiChain[intentItem]{}, state.PolicyChain{}, err
	}
	return normalized, compiled, nil
}

func isASCII(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

func compileItem(item intentItem) state.PolicyItem {
	return state.PolicyItem{
		ID: item.ID, URL: item.URL, Credential: item.Credential, CredentialHeader: item.CredentialHeader,
		RequiredRevision: item.RequiredRevision, RequiresPrincipal: item.RequiresPrincipal, Input: item.Input,
		InspectBlocks: item.InspectBlocks, FailMode: item.FailMode, TimeoutMS: item.TimeoutMS, MaxInflight: item.MaxInflight,
		MaxRequestBytes: item.MaxRequestBytes, OnOversize: item.OnOversize, ForwardHeaders: item.ForwardHeaders,
		WriteHeaders: item.WriteHeaders, AllowMutations: item.AllowMutations, AllowedAuditTagKeys: item.AllowedAuditTagKeys,
		WindowBytes: item.WindowBytes, HoldbackBytes: item.HoldbackBytes, ContextTailBytes: item.ContextTailBytes,
		WindowMaxWaitMS: item.WindowMaxWaitMS, MaxBufferBytes: item.MaxBufferBytes, Params: append([]byte(nil), item.Params...),
	}
}

func setCompiledStage(chain *state.PolicyChain, stage string, index int, item state.PolicyItem) {
	switch stage {
	case state.StageIngress:
		chain.Ingress[index] = item
	case state.StageRequest:
		chain.Request[index] = item
	case state.StageResponse:
		chain.Response[index] = item
	case state.StageResponseStream:
		chain.ResponseStream[index] = item
	}
}

func firstJSONByte(raw []byte) byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0
	}

	return trimmed[0]
}

func ensureDecoderEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON")
		}

		return err
	}

	return nil
}
