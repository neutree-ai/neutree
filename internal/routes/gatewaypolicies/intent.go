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
	state.PolicyItem

	Builtin         string          `json:"builtin,omitempty"`
	Config          json.RawMessage `json:"config,omitempty"`
	ClearCredential bool            `json:"clear_credential,omitempty"`
	HasCredential   bool            `json:"has_credential,omitempty"`
	fields          map[string]bool
}

type outputItem intentItem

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

	value.fields = make(map[string]bool, len(fields))

	for key := range fields {
		if strings.ToLower(key) != key || !isASCII(key) {
			return errors.New("policy item field names must be lowercase ASCII")
		}

		value.fields[key] = true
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

func normalizeChain(chain apiChain[intentItem]) (apiChain[intentItem], state.PolicyChain, error) {
	chain.Ingress = normalizeEmpty(chain.Ingress)
	chain.Request = normalizeEmpty(chain.Request)
	chain.Response = normalizeEmpty(chain.Response)
	chain.ResponseStream = normalizeEmpty(chain.ResponseStream)

	compiled := state.PolicyChain{
		Ingress: make([]state.PolicyItem, len(chain.Ingress)), Request: make([]state.PolicyItem, len(chain.Request)),
		Response: make([]state.PolicyItem, len(chain.Response)), ResponseStream: make([]state.PolicyItem, len(chain.ResponseStream)),
	}

	for _, stage := range state.PolicyStages() {
		items := chain.Stage(stage)
		policies := compiled.Stage(stage)
		seen := map[string]bool{}

		for index := range items {
			item, err := normalizeItem(stage, items[index], &policies[index])
			if err != nil {
				return chain, state.PolicyChain{}, fmt.Errorf("policy %s item %d: %w", stage, index, err)
			}

			if seen[item.ID] {
				return chain, state.PolicyChain{}, fmt.Errorf("duplicate policy id %q in %s", item.ID, stage)
			}

			seen[item.ID] = true
			items[index] = item
		}
	}

	if len(chain.Ingress)+len(chain.Request)+len(chain.Response)+len(chain.ResponseStream) == 0 {
		return chain, state.PolicyChain{}, errors.New("policy chain is empty")
	}

	if err := validateBuiltinStages(chain); err != nil {
		return chain, state.PolicyChain{}, err
	}

	return chain, compiled, nil
}

func normalizeEmpty[T any](items []T) []T {
	if items == nil {
		return []T{}
	}

	return items
}

func normalizeItem(stage string, item intentItem, dst *state.PolicyItem) (intentItem, error) {
	if item.Builtin != "" {
		return prepareBuiltin(stage, item, dst)
	}

	item.HasCredential = false

	if item.fields["config"] {
		return item, errors.New("custom callout cannot specify config")
	}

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

	*dst = item.PolicyItem
	dst.Params = bytes.Clone(item.Params)

	return item, nil
}

func NormalizeAndCompile(baseURL, scopeKey string, chain apiChain[intentItem]) (apiChain[intentItem], state.PolicyChain, error) {
	normalized, compiled, err := normalizeChain(chain)
	if err != nil {
		return apiChain[intentItem]{}, state.PolicyChain{}, err
	}

	if err := resolveBuiltinURLs(baseURL, normalized, compiled); err != nil {
		return apiChain[intentItem]{}, state.PolicyChain{}, err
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
