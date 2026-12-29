package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/http/httpguts"
)

const (
	StageIngress        = "ingress"
	StageRequest        = "request"
	StageResponse       = "response"
	StageResponseStream = "response_stream"
	InputConversation   = "conversation"
	FailOpen            = "open"

	PolicyScopeGlobal      = "global"
	PolicyScopeWorkspace   = "workspace:"
	PolicyScopeRoute       = "route:"
	DefaultMaxRequestBytes = 512 << 10
	MaxMaxRequestBytes     = 8 << 20
	DefaultMaxBufferBytes  = 256 << 10
	MaxMaxBufferBytes      = 2 << 20
	MaxPolicyInflight      = 4096
	MaxAuditTagKeys        = 16
	defaultFailMode        = "close"
	defaultOnOversize      = "reject"
	truncateOversize       = "truncate"
)

var policyStages = []string{StageIngress, StageRequest, StageResponse, StageResponseStream}

// PolicyChain is the complete ordered policy list for one scope. Keeping the
// list in one entry makes replacement atomic and keeps ordering explicit.
type PolicyChain struct {
	Ingress        []PolicyItem `json:"ingress,omitempty"`
	Request        []PolicyItem `json:"request,omitempty"`
	Response       []PolicyItem `json:"response,omitempty"`
	ResponseStream []PolicyItem `json:"response_stream,omitempty"`
	Invalid        bool         `json:"-"`
}

type PolicyItem struct {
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
}

func ValidatePolicyScope(scope string, chain PolicyChain) error {
	if !validScope(scope) {
		return fmt.Errorf("invalid policy scope %q", scope)
	}

	if chain.Invalid {
		if len(chain.Ingress) > 0 || len(chain.Request) > 0 || len(chain.Response) > 0 || len(chain.ResponseStream) > 0 {
			return errors.New("invalid policy sentinel cannot contain items")
		}

		return nil
	}

	for _, stage := range policyStages {
		group := chain.Stage(stage)
		seen := map[string]bool{}

		for _, item := range group {
			if err := item.Validate(); err != nil {
				return err
			}

			if err := item.validateStage(stage); err != nil {
				return fmt.Errorf("policy %s/%s: %w", scope, item.ID, err)
			}

			if seen[item.ID] {
				return fmt.Errorf("duplicate policy id %q", item.ID)
			}

			seen[item.ID] = true
		}
	}

	return nil
}

func (p PolicyItem) validateStage(stage string) error {
	for _, mutation := range p.AllowMutations {
		if !p.SupportsMutation(stage, mutation) {
			return fmt.Errorf("unsupported %s mutation %q", stage, mutation)
		}
	}

	for _, b := range p.InspectBlocks {
		if stage != StageResponse && stage != StageResponseStream || b != "text" && b != "thinking" && b != "tool_use" {
			return fmt.Errorf("invalid inspect_blocks entry %q", b)
		}
	}

	switch p.Input {
	case "":
	case InputConversation:
		if stage == StageIngress {
			return errors.New("ingress only supports metadata")
		}
	case "metadata":
		if stage == StageResponse || stage == StageResponseStream {
			return errors.New("output requires conversation input")
		}
	default:
		return errors.New("invalid input mode")
	}

	if stage == StageResponseStream && p.TimeoutMS > 5000 {
		return errors.New("stream window timeout exceeds 5s")
	}

	if (p.MaxRequestBytes > 0 || p.OnOversize == "truncate") &&
		(stage != StageRequest || p.Input != InputConversation) {
		return errors.New("request size limits require request conversation input")
	}

	if stage == StageResponseStream {
		window := p.WindowBytes
		if window == 0 {
			window = 512
		}

		buffer := p.MaxBufferBytes
		if buffer == 0 {
			buffer = DefaultMaxBufferBytes
		}

		if window+p.HoldbackBytes > buffer {
			return errors.New("stream window and holdback exceed buffer limit")
		}
	}

	if p.WindowBytes != 0 && p.WindowBytes < 4 || p.WindowMaxWaitMS != 0 && p.WindowMaxWaitMS < 10 {
		return errors.New("stream window too small")
	}

	return nil
}

// SupportsMutation defines the stage contract for configured and returned mutations.
func (p PolicyItem) SupportsMutation(stage, mutation string) bool {
	switch mutation {
	case "audit_tags":
		return true
	case "set_headers":
		return stage == StageIngress || stage == StageRequest
	case "model":
		return stage == StageRequest
	case "messages", "system_prompt_prefix":
		return stage == StageRequest && p.Input == InputConversation
	case "text":
		return stage == StageResponse || stage == StageResponseStream
	default:
		return false
	}
}

func validScope(scope string) bool {
	switch {
	case scope == PolicyScopeGlobal:
		return true
	case strings.HasPrefix(scope, PolicyScopeWorkspace):
		return validName(strings.TrimPrefix(scope, PolicyScopeWorkspace))
	case strings.HasPrefix(scope, PolicyScopeRoute):
		parts := strings.Split(strings.TrimPrefix(scope, PolicyScopeRoute), "/")
		return len(parts) == 5 && parts[0] == "" && parts[1] == "workspace" && validName(parts[2]) &&
			(parts[3] == "endpoint" || parts[3] == "external-endpoint") && validName(parts[4])
	default:
		return false
	}
}

func ValidPolicyScope(scope string) bool { return validScope(scope) }

func (p PolicyItem) Validate() error {
	if !validName(p.ID) || len(p.ID) > 64 {
		return fmt.Errorf("invalid policy id %q", p.ID)
	}

	u, err := url.Parse(p.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid policy URL")
	}

	if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsUnspecified() {
		return errors.New("policy URL cannot use an unspecified address")
	}

	if p.RequiresPrincipal {
		return errors.New("principal-dependent callouts require gateway-managed authentication")
	}

	failMode := p.FailMode
	if failMode == "" {
		failMode = defaultFailMode
	}

	if failMode != defaultFailMode && failMode != FailOpen {
		return fmt.Errorf("invalid policy fail_mode %q", p.FailMode)
	}

	if err := p.validateOversize(); err != nil {
		return err
	}

	if err := p.validateLimits(); err != nil {
		return err
	}

	if err := p.validateFields(); err != nil {
		return err
	}

	return nil
}

func (p PolicyItem) validateFields() error {
	for _, v := range append(append(slices.Clone(p.AllowMutations), p.InspectBlocks...), p.AllowedAuditTagKeys...) {
		if strings.TrimSpace(v) == "" || len(v) > 64 || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("invalid policy option %q", v)
		}
	}

	for _, name := range append(slices.Clone(p.ForwardHeaders), p.WriteHeaders...) {
		if err := ValidatePolicyHeaderName(name); err != nil {
			return err
		}
	}

	for _, key := range p.AllowedAuditTagKeys {
		if err := ValidateAuditTagKey(key); err != nil {
			return err
		}
	}

	if p.Credential != "" {
		if len(p.Credential) > 8192 || strings.TrimSpace(p.Credential) == "" ||
			!httpguts.ValidHeaderFieldValue(p.Credential) {
			return errors.New("invalid policy credential")
		}
	}

	if p.CredentialHeader != "" && !httpguts.ValidHeaderFieldName(p.CredentialHeader) {
		return errors.New("invalid policy credential_header")
	}

	return nil
}

func (p PolicyItem) validateOversize() error {
	onOversize := p.OnOversize
	if onOversize == "" {
		onOversize = defaultOnOversize
	}

	if onOversize != defaultOnOversize && onOversize != truncateOversize {
		return fmt.Errorf("invalid policy on_oversize %q", p.OnOversize)
	}

	if onOversize == truncateOversize && slices.Contains(p.AllowMutations, "messages") {
		return errors.New("messages mutation requires on_oversize reject")
	}

	return nil
}

func ValidatePolicyHeaderName(name string) error {
	k := strings.ToLower(strings.ReplaceAll(name, "_", "-"))
	if !httpguts.ValidHeaderFieldName(name) || strings.HasPrefix(k, "x-neutree-internal-") ||
		strings.HasPrefix(k, "x-consumer-") || strings.HasPrefix(k, "content-") || strings.HasPrefix(k, "x-forwarded-") {
		return fmt.Errorf("invalid or forbidden policy header %q", name)
	}

	switch k {
	case "authorization", "proxy-authorization", "host", "cookie", "set-cookie", "x-api-key", "api-key", "apikey", "kong-apikey",
		"connection", "proxy-connection", "proxy-authenticate", "transfer-encoding", "te", "trailer", "upgrade", "keep-alive", "forwarded", "x-request-id":
		return fmt.Errorf("invalid or forbidden policy header %q", name)
	}

	return nil
}

func ValidateAuditTagKey(key string) error {
	if key == "" || len(key) > 32 || !httpguts.ValidHeaderFieldName(key) {
		return fmt.Errorf("invalid audit tag key %q", key)
	}

	return nil
}

func normalizePolicyItem(p PolicyItem) PolicyItem {
	if p.FailMode == "" {
		p.FailMode = defaultFailMode
	}

	if p.OnOversize == "" {
		p.OnOversize = defaultOnOversize
	}

	return p
}

func normalizePolicyChain(c PolicyChain) PolicyChain {
	c = c.Clone()
	for i := range c.Ingress {
		c.Ingress[i] = normalizePolicyItem(c.Ingress[i])
	}

	for i := range c.Request {
		c.Request[i] = normalizePolicyItem(c.Request[i])
	}

	for i := range c.Response {
		c.Response[i] = normalizePolicyItem(c.Response[i])
	}

	for i := range c.ResponseStream {
		c.ResponseStream[i] = normalizePolicyItem(c.ResponseStream[i])
	}

	return c
}

func validateParams(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}

	if len(raw) > 64<<10 {
		return errors.New("policy params exceed 64 KiB raw limit")
	}

	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return errors.New("policy params must be a JSON object")
	}

	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return errors.New("policy params must be valid JSON")
	}

	if compact.Len() > 16<<10 {
		return errors.New("policy params exceed 16 KiB")
	}

	return nil
}

func (p PolicyItem) validateLimits() error {
	if err := validateParams(p.Params); err != nil {
		return err
	}

	if len(p.RequiredRevision) > 128 {
		return errors.New("policy required_revision exceeds 128 bytes")
	}

	if p.TimeoutMS < 0 || p.TimeoutMS > 10000 || p.MaxInflight < 0 || p.MaxInflight > MaxPolicyInflight || p.MaxRequestBytes < 0 || p.MaxRequestBytes > MaxMaxRequestBytes {
		return errors.New("policy limits out of range")
	}

	if p.WindowBytes < 0 || p.WindowBytes > 16<<10 ||
		p.HoldbackBytes < 0 || p.HoldbackBytes > 4096 || p.ContextTailBytes < 0 || p.ContextTailBytes > 4096 ||
		p.WindowMaxWaitMS < 0 || p.WindowMaxWaitMS > 2000 || p.MaxBufferBytes < 0 || p.MaxBufferBytes > MaxMaxBufferBytes {
		return errors.New("policy stream limits out of range")
	}

	if len(p.AllowedAuditTagKeys) > MaxAuditTagKeys || len(p.ForwardHeaders) > 16 || len(p.WriteHeaders) > 8 {
		return errors.New("policy header or audit key limit exceeded")
	}

	return nil
}

func validName(s string) bool {
	return s != "" && len(s) <= 128 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "/#") && strings.IndexFunc(s, unicode.IsControl) < 0
}

func (c PolicyChain) Clone() PolicyChain {
	c.Ingress = clonePolicies(c.Ingress)
	c.Request = clonePolicies(c.Request)
	c.Response = clonePolicies(c.Response)
	c.ResponseStream = clonePolicies(c.ResponseStream)

	return c
}

func clonePolicies(in []PolicyItem) []PolicyItem {
	out := slices.Clone(in)
	for i := range out {
		out[i].InspectBlocks = slices.Clone(out[i].InspectBlocks)
		out[i].ForwardHeaders = slices.Clone(out[i].ForwardHeaders)
		out[i].WriteHeaders = slices.Clone(out[i].WriteHeaders)
		out[i].AllowMutations = slices.Clone(out[i].AllowMutations)
		out[i].AllowedAuditTagKeys = slices.Clone(out[i].AllowedAuditTagKeys)
		out[i].Params = bytes.Clone(out[i].Params)
	}

	return out
}

func (c PolicyChain) Stage(stage string) []PolicyItem {
	switch stage {
	case StageIngress:
		return c.Ingress
	case StageRequest:
		return c.Request
	case StageResponse:
		return c.Response
	case StageResponseStream:
		return c.ResponseStream
	default:
		return nil
	}
}

func PolicyStages() []string { return slices.Clone(policyStages) }
