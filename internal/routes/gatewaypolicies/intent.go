package gatewaypolicies

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	builtinHeaderModifier   = "header_modifier"
	builtinSystemPrompt     = "system_prompt"
	builtinContentGuardrail = "content_guardrail"
	defaultGuardrailDeny    = "request blocked by content guardrail"
	defaultFailModeClose    = "close"
)

var builtinNames = map[string]bool{
	builtinHeaderModifier:   true,
	builtinSystemPrompt:     true,
	builtinContentGuardrail: true,
}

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

	Builtin         string          `json:"builtin,omitempty"`
	Config          json.RawMessage `json:"config,omitempty"`
	ClearCredential bool            `json:"clear_credential,omitempty"`
	HasCredential   bool            `json:"has_credential,omitempty"`
	fields          map[string]bool
	headerNames     []string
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
	i.fields = make(map[string]bool, len(fields))
	for key := range fields {
		i.fields[key] = true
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

	if err := validateBuiltinStages(chain); err != nil {
		return chain, err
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

//nolint:wsl
func normalizeItem(stage string, item intentItem) (intentItem, error) {
	if item.Builtin == "" {
		item.HasCredential = false
		if item.fields != nil && item.fields["config"] {
			return item, errors.New("custom callout cannot specify config")
		}
		if item.FailMode == "" {
			item.FailMode = defaultFailModeClose
		}
		for _, header := range append(slices.Clone(item.ForwardHeaders), item.WriteHeaders...) {
			if !httpguts.ValidHeaderFieldName(header) || !callout.HeaderAllowed(header, []string{header}) {
				return item, fmt.Errorf("invalid custom callout header %q", header)
			}
		}
		if len(item.WriteHeaders) > 0 && stage != state.StageIngress && stage != state.StageRequest {
			return item, errors.New("write_headers are only valid in ingress or request stage")
		}
		return item, nil
	}

	if !builtinNames[item.Builtin] {
		return item, fmt.Errorf("invalid builtin %q", item.Builtin)
	}
	if item.HasCredential || item.ClearCredential {
		return item, errors.New("builtin policy cannot use credentials")
	}
	for _, field := range []string{
		"url", "credential", "clear_credential", "credential_header", "params", "timeout_ms", "input",
		"forward_headers", "allow_mutations", "write_headers", "inspect_blocks", "on_oversize", "allowed_audit_tag_keys",
		"max_inflight", "max_request_bytes", "required_revision", "requires_principal", "window_bytes", "holdback_bytes",
		"context_tail_bytes", "window_max_wait_ms", "max_buffer_bytes",
	} {
		if item.fields != nil && item.fields[field] {
			return item, fmt.Errorf("builtin policy cannot specify %s", field)
		}
	}
	if item.Config == nil {
		return item, errors.New("builtin policy requires config")
	}
	if item.FailMode == "" {
		item.FailMode = defaultFailModeClose
		if item.Builtin == builtinHeaderModifier {
			item.FailMode = "open"
		}
	}

	switch item.Builtin {
	case builtinHeaderModifier:
		if stage != state.StageRequest {
			return item, errors.New("header_modifier is only valid in request stage")
		}
		config, headerNames, err := normalizeHeaderConfig(item.Config)
		if err != nil {
			return item, err
		}
		item.Config = config
		item.headerNames = headerNames
	case builtinSystemPrompt:
		if stage != state.StageRequest {
			return item, errors.New("system_prompt is only valid in request stage")
		}
		config, err := normalizeSystemPromptConfig(item.Config)
		if err != nil {
			return item, err
		}
		item.Config = config
	case builtinContentGuardrail:
		if stage == state.StageIngress {
			return item, errors.New("content_guardrail is not valid in ingress stage")
		}
		config, err := normalizeContentGuardrailConfig(item.Config)
		if err != nil {
			return item, err
		}
		item.Config = config
	}

	return item, nil
}

func validateBuiltinStages(chain apiChain[intentItem]) error {
	type occurrence struct {
		config   []byte
		failMode string
		stages   map[string]bool
	}
	seen := map[string]*occurrence{}

	for _, stage := range state.PolicyStages() {
		for _, item := range chain.Stage(stage) {
			if item.Builtin == "" {
				continue
			}

			key := item.ID
			record := seen[key]

			if record == nil {
				record = &occurrence{config: item.Config, failMode: item.FailMode, stages: map[string]bool{}}
				seen[key] = record
			} else if record.failMode != item.FailMode || !bytes.Equal(record.config, item.Config) {
				return fmt.Errorf("builtin policy %q has inconsistent configuration across stages", item.ID)
			}

			record.stages[stage] = true
		}
	}

	for _, record := range seen {
		if !record.stages[state.StageResponse] && !record.stages[state.StageResponseStream] {
			continue
		}

		if !record.stages[state.StageResponse] || !record.stages[state.StageResponseStream] {
			return errors.New("content_guardrail output detection requires response and response_stream together")
		}
	}

	return nil
}

//nolint:wsl
func NormalizeAndCompile(baseURL, scopeKey string, chain apiChain[intentItem]) (apiChain[intentItem], state.PolicyChain, error) {
	normalized, err := normalizeChain(chain)
	if err != nil {
		return apiChain[intentItem]{}, state.PolicyChain{}, err
	}

	var base *url.URL
	if baseURL != "" {
		base, err = parseBuiltinBaseURL(baseURL)
		if err != nil {
			return apiChain[intentItem]{}, state.PolicyChain{}, err
		}
	}

	compiled := state.PolicyChain{
		Ingress: make([]state.PolicyItem, len(normalized.Ingress)), Request: make([]state.PolicyItem, len(normalized.Request)),
		Response: make([]state.PolicyItem, len(normalized.Response)), ResponseStream: make([]state.PolicyItem, len(normalized.ResponseStream)),
	}
	for _, stage := range state.PolicyStages() {
		for index, item := range normalized.Stage(stage) {
			if item.Builtin != "" && base == nil {
				return apiChain[intentItem]{}, state.PolicyChain{}, errors.New("built-in callout service is not configured")
			}
			compiledItem := compileItem(base, stage, item)
			setCompiledStage(&compiled, stage, index, compiledItem)
		}
	}
	if err := state.ValidatePolicyScope(scopeKey, compiled); err != nil {
		return apiChain[intentItem]{}, state.PolicyChain{}, err
	}
	return normalized, compiled, nil
}

func parseBuiltinBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("invalid callout builtin base URL")
	}

	return u, nil
}

func ValidateBuiltinBaseURL(raw string) error {
	if raw == "" {
		return nil
	}

	_, err := parseBuiltinBaseURL(raw)

	return err
}

func isASCII(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

//nolint:wsl
func compileItem(base *url.URL, stage string, item intentItem) state.PolicyItem {
	if item.Builtin == "" {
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

	common := state.PolicyItem{ID: item.ID, URL: base.String(), FailMode: item.FailMode, Params: bytes.Clone(item.Config), OnOversize: "reject"}
	switch item.Builtin {
	case builtinHeaderModifier:
		common.URL += "/v1/header-modifier"
		common.Input = "metadata"
		common.AllowMutations = []string{"set_headers", "audit_tags"}
		common.AllowedAuditTagKeys = []string{"header_modifier_applied"}
		common.WriteHeaders = append([]string(nil), item.headerNames...)
	case builtinSystemPrompt:
		common.URL += "/v1/system-prompt"
		common.Input = state.InputConversation
		common.AllowMutations = []string{"system_prompt_prefix", "audit_tags"}
		common.AllowedAuditTagKeys = []string{"system_prompt_applied"}
	case builtinContentGuardrail:
		common.URL += "/v1/content-guardrail"
		common.Input = state.InputConversation
		common.AllowedAuditTagKeys = []string{"guardrail_checked", "keyword_match", "keyword_action", "pii_match", "pii_action"}
		if stage == state.StageRequest {
			common.AllowMutations = []string{"messages", "audit_tags"}
		} else {
			common.InspectBlocks = []string{"text"}
			common.AllowMutations = []string{"text", "audit_tags"}
		}
		if stage == state.StageResponseStream {
			common.WindowBytes, common.HoldbackBytes, common.ContextTailBytes, common.WindowMaxWaitMS = 256, 128, 128, 80
		}
	}
	return common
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

type headerModifierConfig struct {
	Headers []headerConfigEntry `json:"headers"`
}
type headerConfigEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
type systemPromptConfig struct {
	Prefix string `json:"prefix"`
}
type contentGuardrailConfig struct {
	Keywords      []string `json:"keywords,omitempty"`
	KeywordAction string   `json:"keyword_action,omitempty"`
	DenyMessage   string   `json:"deny_message,omitempty"`
	PIITypes      []string `json:"pii_types,omitempty"`
	PIIAction     string   `json:"pii_action,omitempty"`
}

//nolint:wsl
func normalizeHeaderConfig(raw json.RawMessage) (json.RawMessage, []string, error) {
	var config headerModifierConfig
	if err := decodeObject(raw, &config); err != nil {
		return nil, nil, err
	}
	if len(config.Headers) < 1 || len(config.Headers) > 8 {
		return nil, nil, errors.New("header_modifier requires 1 to 8 headers")
	}
	seen := map[string]bool{}
	names := make([]string, 0, len(config.Headers))
	for _, header := range config.Headers {
		validName := len(header.Name) > 0 && len(header.Name) <= 128 && strings.TrimSpace(header.Name) == header.Name &&
			httpguts.ValidHeaderFieldName(header.Name)
		allowed := callout.HeaderAllowed(header.Name, []string{header.Name})
		if !validName || !allowed {
			return nil, nil, fmt.Errorf("invalid header name %q", header.Name)
		}
		key := strings.ToLower(header.Name)
		if seen[key] {
			return nil, nil, fmt.Errorf("duplicate header name %q", header.Name)
		}
		seen[key] = true
		if len(header.Value) > 8192 || !httpguts.ValidHeaderFieldValue(header.Value) {
			return nil, nil, fmt.Errorf("invalid header value for %q", header.Name)
		}
		names = append(names, header.Name)
	}
	normalized, err := json.Marshal(config)
	if err != nil {
		return nil, nil, err
	}
	return normalized, names, nil
}

func normalizeSystemPromptConfig(raw json.RawMessage) (json.RawMessage, error) {
	var config systemPromptConfig
	if err := decodeObject(raw, &config); err != nil {
		return nil, err
	}

	if len(config.Prefix) == 0 || len(config.Prefix) > 4096 || !utf8.ValidString(config.Prefix) || strings.TrimSpace(config.Prefix) == "" {
		return nil, errors.New("system_prompt prefix must be 1 to 4096 nonblank UTF-8 bytes")
	}

	return json.Marshal(config)
}

//nolint:gocyclo,wsl
func normalizeContentGuardrailConfig(raw json.RawMessage) (json.RawMessage, error) {
	var config contentGuardrailConfig
	if err := decodeObject(raw, &config); err != nil {
		return nil, err
	}
	if len(config.Keywords) > 32 || len(config.PIITypes) > 2 || len(config.Keywords) == 0 && len(config.PIITypes) == 0 {
		return nil, errors.New("content_guardrail requires bounded keywords or pii_types")
	}
	seen := map[string]bool{}
	for _, keyword := range config.Keywords {
		if len(keyword) == 0 || len(keyword) > 64 || strings.TrimSpace(keyword) == "" || !utf8.ValidString(keyword) || seen[keyword] {
			return nil, errors.New("invalid or duplicate content guardrail keyword")
		}
		seen[keyword] = true
	}
	if len(config.Keywords) > 0 {
		if config.KeywordAction != "deny" && config.KeywordAction != "audit" {
			return nil, errors.New("keyword_action is required when keywords are enabled")
		}
		if config.KeywordAction == "deny" {
			if config.DenyMessage == "" {
				config.DenyMessage = defaultGuardrailDeny
			} else if len(config.DenyMessage) > 512 || strings.TrimSpace(config.DenyMessage) == "" || !utf8.ValidString(config.DenyMessage) {
				return nil, errors.New("invalid deny_message")
			}
		} else if config.DenyMessage != "" {
			return nil, errors.New("deny_message requires keyword_action deny")
		}
	} else if config.KeywordAction != "" || config.DenyMessage != "" {
		return nil, errors.New("keyword fields require keywords")
	}
	if len(config.PIITypes) > 0 {
		if config.PIIAction != "mask" && config.PIIAction != "audit" {
			return nil, errors.New("pii_action is required when pii_types are enabled")
		}
		seen = map[string]bool{}
		for _, typ := range config.PIITypes {
			if typ != "cn_phone" && typ != "cn_id_card" || seen[typ] {
				return nil, errors.New("invalid or duplicate pii_type")
			}
			seen[typ] = true
		}
	} else if config.PIIAction != "" {
		return nil, errors.New("pii_action requires pii_types")
	}
	config.Keywords = normalizeStrings(config.Keywords)
	config.PIITypes = normalizeStrings(config.PIITypes)
	return json.Marshal(config)
}

func normalizeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}

	return values
}

//nolint:wsl
func decodeObject(raw json.RawMessage, target any) error {
	if firstJSONByte(raw) != '{' {
		return errors.New("config must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}

	return ensureDecoderEOF(decoder)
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
