package gatewaypolicies

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"

	"github.com/neutree-ai/neutree/internal/calloutbuiltin"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	builtinHeaderModifier   = "header_modifier"
	builtinSystemPrompt     = "system_prompt"
	builtinContentGuardrail = "content_guardrail"
	defaultGuardrailDeny    = "request blocked by content guardrail"
)

type builtinSpec struct {
	path            string
	defaultFailMode string
	pairedOutput    bool
	prepare         func(stage string, raw json.RawMessage, dst *state.PolicyItem) (json.RawMessage, error)
}

var builtins = map[string]builtinSpec{
	builtinHeaderModifier: {
		path:            "/v1/header-modifier",
		defaultFailMode: state.FailOpen,
		prepare:         prepareHeaderModifier,
	},
	builtinSystemPrompt: {
		path:            "/v1/system-prompt",
		defaultFailMode: defaultFailModeClose,
		prepare:         prepareSystemPrompt,
	},
	builtinContentGuardrail: {
		path:            "/v1/content-guardrail",
		defaultFailMode: defaultFailModeClose,
		pairedOutput:    true,
		prepare:         prepareContentGuardrail,
	},
}

func prepareBuiltin(stage string, item intentItem, dst *state.PolicyItem) (intentItem, error) {
	spec, ok := builtins[item.Builtin]
	if !ok {
		return item, fmt.Errorf("invalid builtin %q", item.Builtin)
	}

	if item.HasCredential || item.ClearCredential {
		return item, errors.New("builtin policy cannot use credentials")
	}

	disallowed := make([]string, 0, len(item.fields))

	for field := range item.fields {
		if field != "id" && field != "builtin" && field != "config" && field != "fail_mode" {
			disallowed = append(disallowed, field)
		}
	}

	sort.Strings(disallowed)

	if len(disallowed) > 0 {
		return item, fmt.Errorf("builtin policy cannot specify %s", disallowed[0])
	}

	if item.Config == nil {
		return item, errors.New("builtin policy requires config")
	}

	if item.FailMode == "" {
		item.FailMode = spec.defaultFailMode
	}

	dst.OnOversize = "reject"

	config, err := spec.prepare(stage, item.Config, dst)
	if err != nil {
		return item, err
	}

	item.Config = config
	dst.ID = item.ID
	dst.URL = spec.path
	dst.FailMode = item.FailMode
	dst.Params = bytes.Clone(config)

	return item, nil
}

func validateBuiltinStages(chain apiChain[intentItem]) error {
	type occurrence struct {
		name     string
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

			record := seen[item.ID]
			if record == nil {
				record = &occurrence{name: item.Builtin, config: item.Config, failMode: item.FailMode, stages: map[string]bool{}}
				seen[item.ID] = record
			} else if record.failMode != item.FailMode || !bytes.Equal(record.config, item.Config) {
				return fmt.Errorf("builtin policy %q has inconsistent configuration across stages", item.ID)
			}

			record.stages[stage] = true
		}
	}

	for _, record := range seen {
		if builtins[record.name].pairedOutput && record.stages[state.StageResponse] != record.stages[state.StageResponseStream] {
			return fmt.Errorf("%s output detection requires response and response_stream together", record.name)
		}
	}

	return nil
}

// Resolve the prepared paths only after validating every intent and stage pair.
func resolveBuiltinURLs(baseURL string, chain apiChain[intentItem], compiled state.PolicyChain) error {
	if baseURL != "" {
		base, err := parseBuiltinBaseURL(baseURL)
		if err != nil {
			return err
		}

		baseURL = base.String()
	}

	for _, stage := range state.PolicyStages() {
		policies := compiled.Stage(stage)

		for index, item := range chain.Stage(stage) {
			if item.Builtin == "" {
				continue
			}

			if baseURL == "" {
				return errors.New("built-in callout service is not configured")
			}

			policies[index].URL = baseURL + policies[index].URL
		}
	}

	return nil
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

type headerModifierConfig struct {
	Headers []headerConfigEntry `json:"headers"`
}

type headerConfigEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func prepareHeaderModifier(stage string, raw json.RawMessage, dst *state.PolicyItem) (json.RawMessage, error) {
	if stage != state.StageRequest {
		return nil, errors.New("header_modifier is only valid in request stage")
	}

	var config headerModifierConfig
	if err := decodeObject(raw, &config); err != nil {
		return nil, err
	}

	if len(config.Headers) < 1 || len(config.Headers) > 8 {
		return nil, errors.New("header_modifier requires 1 to 8 headers")
	}

	seen := map[string]bool{}
	names := make([]string, 0, len(config.Headers))

	for _, header := range config.Headers {
		validName := len(header.Name) > 0 && len(header.Name) <= 128 && strings.TrimSpace(header.Name) == header.Name &&
			httpguts.ValidHeaderFieldName(header.Name)

		if !validName || state.ValidatePolicyHeaderName(header.Name) != nil {
			return nil, fmt.Errorf("invalid header name %q", header.Name)
		}

		key := strings.ToLower(header.Name)
		if seen[key] {
			return nil, fmt.Errorf("duplicate header name %q", header.Name)
		}

		seen[key] = true

		if len(header.Value) > 8192 || !httpguts.ValidHeaderFieldValue(header.Value) {
			return nil, fmt.Errorf("invalid header value for %q", header.Name)
		}

		names = append(names, header.Name)
	}

	dst.Input = "metadata"
	dst.AllowMutations = []string{"set_headers", "audit_tags"}
	dst.AllowedAuditTagKeys = []string{"header_modifier_applied"}
	dst.WriteHeaders = names

	return json.Marshal(config)
}

type systemPromptConfig struct {
	Prefix string `json:"prefix"`
}

func prepareSystemPrompt(stage string, raw json.RawMessage, dst *state.PolicyItem) (json.RawMessage, error) {
	if stage != state.StageRequest {
		return nil, errors.New("system_prompt is only valid in request stage")
	}

	var config systemPromptConfig
	if err := decodeObject(raw, &config); err != nil {
		return nil, err
	}

	if len(config.Prefix) == 0 || len(config.Prefix) > 4096 || !utf8.ValidString(config.Prefix) || strings.TrimSpace(config.Prefix) == "" {
		return nil, errors.New("system_prompt prefix must be 1 to 4096 nonblank UTF-8 bytes")
	}

	dst.Input = state.InputConversation
	dst.OnOversize = "truncate"
	dst.AllowMutations = []string{"system_prompt_prefix", "audit_tags"}
	dst.AllowedAuditTagKeys = []string{"system_prompt_applied"}

	return json.Marshal(config)
}

type contentGuardrailConfig struct {
	Keywords      []string `json:"keywords,omitempty"`
	KeywordAction string   `json:"keyword_action,omitempty"`
	DenyMessage   string   `json:"deny_message,omitempty"`
	PIITypes      []string `json:"pii_types,omitempty"`
	PIIAction     string   `json:"pii_action,omitempty"`
}

func prepareContentGuardrail(stage string, raw json.RawMessage, dst *state.PolicyItem) (json.RawMessage, error) {
	if stage == state.StageIngress {
		return nil, errors.New("content_guardrail is not valid in ingress stage")
	}

	dst.Input = state.InputConversation
	dst.AllowedAuditTagKeys = []string{"guardrail_checked", "keyword_match", "keyword_action", "pii_match", "pii_action"}

	if stage == state.StageRequest {
		dst.MaxRequestBytes = state.MaxMaxRequestBytes
		dst.TimeoutMS = 3000
		dst.AllowMutations = []string{"messages", "audit_tags"}
	} else {
		dst.InspectBlocks = []string{"text"}
		dst.AllowMutations = []string{"text", "audit_tags"}
	}

	config, err := normalizeContentGuardrailConfig(raw)
	if err != nil {
		return nil, err
	}

	if stage == state.StageResponseStream {
		var normalized contentGuardrailConfig
		if err := decodeObject(config, &normalized); err != nil {
			return nil, err
		}

		dst.WindowBytes = 256
		dst.HoldbackBytes = contentGuardrailHoldbackBytes(normalized)
		dst.ContextTailBytes = 128
		dst.WindowMaxWaitMS = 80
	}

	return config, nil
}

// contentGuardrailHoldbackBytes keeps enough suffix bytes to detect a rule
// split across two response windows. PII detectors use the conservative
// historical value because their formats have different boundary lengths.
func contentGuardrailHoldbackBytes(config contentGuardrailConfig) int {
	if len(config.PIITypes) > 0 {
		return 128
	}

	maxKeywordBytes := 0
	for _, keyword := range config.Keywords {
		maxKeywordBytes = max(maxKeywordBytes, len([]byte(keyword)))
	}

	return max(0, maxKeywordBytes-1)
}

func normalizeContentGuardrailConfig(raw json.RawMessage) (json.RawMessage, error) {
	var config contentGuardrailConfig
	if err := decodeObject(raw, &config); err != nil {
		return nil, err
	}

	if len(config.Keywords) > 32 || len(config.PIITypes) > len(calloutbuiltin.SupportedPIITypes()) || len(config.Keywords) == 0 && len(config.PIITypes) == 0 {
		return nil, errors.New("content_guardrail requires bounded keywords or pii_types")
	}

	if err := config.normalizeKeywords(); err != nil {
		return nil, err
	}

	if len(config.PIITypes) > 0 {
		if config.PIIAction != "mask" && config.PIIAction != "audit" {
			return nil, errors.New("pii_action is required when pii_types are enabled")
		}

		seen := map[string]bool{}

		for _, typ := range config.PIITypes {
			if !calloutbuiltin.IsSupportedPIIType(typ) || seen[typ] {
				return nil, errors.New("invalid or duplicate pii_type")
			}

			seen[typ] = true
		}
	} else if config.PIIAction != "" {
		return nil, errors.New("pii_action requires pii_types")
	}

	return json.Marshal(config)
}

func (config *contentGuardrailConfig) normalizeKeywords() error {
	if len(config.Keywords) == 0 {
		if config.KeywordAction != "" || config.DenyMessage != "" {
			return errors.New("keyword fields require keywords")
		}

		return nil
	}

	seen := map[string]bool{}

	for _, keyword := range config.Keywords {
		if len(keyword) == 0 || len(keyword) > 64 || strings.TrimSpace(keyword) == "" || !utf8.ValidString(keyword) || seen[keyword] {
			return errors.New("invalid or duplicate content guardrail keyword")
		}

		seen[keyword] = true
	}

	switch config.KeywordAction {
	case "deny":
		if config.DenyMessage == "" {
			config.DenyMessage = defaultGuardrailDeny
		} else if len(config.DenyMessage) > 512 || strings.TrimSpace(config.DenyMessage) == "" || !utf8.ValidString(config.DenyMessage) {
			return errors.New("invalid deny_message")
		}
	case "audit":
		if config.DenyMessage != "" {
			return errors.New("deny_message requires keyword_action deny")
		}
	default:
		return errors.New("keyword_action is required when keywords are enabled")
	}

	return nil
}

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
