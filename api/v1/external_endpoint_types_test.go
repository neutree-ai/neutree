package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestExternalEndpointModelRouteStrategyIsOptional(t *testing.T) {
	route := ExternalEndpointModelRoute{
		Model:   "virtual-model",
		Targets: []ExternalEndpointModelRouteTarget{{Upstream: "model-aggr", UpstreamModel: "gpt-6-astra"}},
	}

	data, err := json.Marshal(route)
	assert.NoError(t, err)
	assert.NotContains(t, string(data), `"strategy"`)

	route.Strategy = "weighted"
	data, err = json.Marshal(route)
	assert.NoError(t, err)
	assert.Contains(t, string(data), `"strategy":"weighted"`)
}

func TestExternalEndpointModelRouteTargetWeightPreservesExplicitZero(t *testing.T) {
	zero := 0
	data, err := json.Marshal(ExternalEndpointModelRouteTarget{Weight: &zero})
	assert.NoError(t, err)
	assert.Contains(t, string(data), `"weight":0`)

	data, err = json.Marshal(ExternalEndpointModelRouteTarget{})
	assert.NoError(t, err)
	assert.NotContains(t, string(data), `"weight"`)
}

func TestAuthHeaderValue(t *testing.T) {
	tests := []struct {
		name string
		auth *ExternalEndpointAuthSpec
		want string
	}{
		{
			name: "bearer type",
			auth: &ExternalEndpointAuthSpec{Type: ExternalEndpointAuthTypeBearer, Credential: "my-token"},
			want: "Bearer my-token",
		},
		{
			name: "api_key type",
			auth: &ExternalEndpointAuthSpec{Type: ExternalEndpointAuthTypeAPIKey, Credential: "sk-abc123"},
			want: "sk-abc123",
		},
		{
			name: "unknown type returns credential directly",
			auth: &ExternalEndpointAuthSpec{Type: "custom", Credential: "raw-value"},
			want: "raw-value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.auth.AuthHeaderValue())
		})
	}
}

func TestExternalEndpoint_Key(t *testing.T) {
	tests := []struct {
		name string
		ee   ExternalEndpoint
		want string
	}{
		{
			name: "nil metadata",
			ee:   ExternalEndpoint{ID: 42},
			want: "default-external-endpoint-42",
		},
		{
			name: "empty workspace",
			ee: ExternalEndpoint{
				ID:       7,
				Metadata: &Metadata{Name: "my-ext"},
			},
			want: "default-external-endpoint-7-my-ext",
		},
		{
			name: "with workspace",
			ee: ExternalEndpoint{
				ID:       3,
				Metadata: &Metadata{Name: "gpt", Workspace: "prod"},
			},
			want: "prod-external-endpoint-3-gpt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.ee.Key())
		})
	}
}

func TestExternalEndpointUpstreamEntryIdentity(t *testing.T) {
	ref := "ep-a"

	tests := []struct {
		name       string
		entry      ExternalEndpointUpstreamEntry
		wantKind   string
		wantRef    string
		wantModels []string
	}{
		{
			name: "endpoint ref entry",
			entry: ExternalEndpointUpstreamEntry{
				EndpointRef:  &ref,
				ModelMapping: map[string]string{"b": "m2", "a": "m1"},
			},
			wantKind: ExternalEndpointUpstreamKindEndpointRef,
			wantRef:  "ep-a",
			// sorted so the derived status is stable across reconciles
			wantModels: []string{"a", "b"},
		},
		{
			name: "external upstream entry",
			entry: ExternalEndpointUpstreamEntry{
				Upstream: &ExternalEndpointUpstreamSpec{URL: "https://api.openai.com/v1"},
				Auth:     &ExternalEndpointAuthSpec{Type: ExternalEndpointAuthTypeBearer, Credential: "sk-secret"},
			},
			wantKind:   ExternalEndpointUpstreamKindExternal,
			wantRef:    "https://api.openai.com/v1",
			wantModels: nil,
		},
		{
			// userinfo in the URL is a credential; it must not reach the status
			name: "external upstream entry with embedded credentials",
			entry: ExternalEndpointUpstreamEntry{
				Upstream: &ExternalEndpointUpstreamSpec{URL: "https://user:sk-secret@api.example.com/v1"},
			},
			wantKind: ExternalEndpointUpstreamKindExternal,
			wantRef:  "https://api.example.com/v1",
		},
		{
			// providers commonly pass the key as a query parameter
			name: "external upstream entry with credential in query",
			entry: ExternalEndpointUpstreamEntry{
				Upstream: &ExternalEndpointUpstreamSpec{URL: "https://api.example.com/v1?api-key=sk-secret"},
			},
			wantKind: ExternalEndpointUpstreamKindExternal,
			wantRef:  "https://api.example.com/v1",
		},
		{
			name: "unparsable upstream url is not echoed back",
			entry: ExternalEndpointUpstreamEntry{
				Upstream: &ExternalEndpointUpstreamSpec{URL: "://sk-secret@nope"},
			},
			wantKind: ExternalEndpointUpstreamKindExternal,
			wantRef:  unparsableUpstreamURL,
		},
		{
			name:     "entry with neither ref nor upstream",
			entry:    ExternalEndpointUpstreamEntry{},
			wantKind: ExternalEndpointUpstreamKindExternal,
			wantRef:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantKind, tt.entry.Kind())
			assert.Equal(t, tt.wantRef, tt.entry.Ref())
			assert.Equal(t, tt.wantModels, tt.entry.ExposedModels())
			// the identity is safe to publish in status: it never carries the credential
			assert.NotContains(t, tt.entry.Ref(), "sk-secret")
		})
	}
}

func TestUpstreamResolveSupportedProtocols(t *testing.T) {
	for _, upstream := range []*ExternalEndpointUpstreamSpec{nil, {}, {SupportedProtocols: []string{}}} {
		assert.Equal(t, []string{ProtocolOpenAIChat}, upstream.ResolveSupportedProtocols())
	}

	upstream := &ExternalEndpointUpstreamSpec{SupportedProtocols: []string{ProtocolAnthropicMessages, ProtocolOpenAIChat}}
	assert.Equal(t, []string{ProtocolAnthropicMessages, ProtocolOpenAIChat}, upstream.ResolveSupportedProtocols())
}

func TestValidateModelDefaultParameters(t *testing.T) {
	tests := []struct {
		name    string
		params  map[string]json.RawMessage
		wantErr string
	}{
		{name: "nil map", params: nil},
		{name: "empty map", params: map[string]json.RawMessage{}},
		{
			name: "valid scalar and nested json values",
			params: map[string]json.RawMessage{
				"temperature":      json.RawMessage(`0.7`),
				"max_tokens":       json.RawMessage(`4096`),
				"reasoning_effort": json.RawMessage(`"medium"`),
				"safe_max":         json.RawMessage(`9007199254740991`),
				"safe_min":         json.RawMessage(`-9007199254740991`),
				"thinking":         json.RawMessage(`{"type":"enabled","budget_tokens":1024}`),
			},
		},
		{
			name:    "empty key",
			params:  map[string]json.RawMessage{"  ": json.RawMessage(`1`)},
			wantErr: "must not be empty",
		},
		{
			name:    "reserved key case insensitive",
			params:  map[string]json.RawMessage{"Model": json.RawMessage(`"gpt-4"`)},
			wantErr: "reserved default parameter",
		},
		{
			name:    "reserved tools key",
			params:  map[string]json.RawMessage{"tools": json.RawMessage(`[]`)},
			wantErr: "reserved default parameter",
		},
		{
			name:    "reserved choice count",
			params:  map[string]json.RawMessage{"n": json.RawMessage(`2`)},
			wantErr: "reserved default parameter",
		},
		{
			name:    "reserved item reference key",
			params:  map[string]json.RawMessage{"item_reference": json.RawMessage(`"item-1"`)},
			wantErr: "reserved default parameter",
		},
		{
			name:    "unsafe positive integer",
			params:  map[string]json.RawMessage{"seed": json.RawMessage(`9007199254740992`)},
			wantErr: "safe integer range",
		},
		{
			name:    "nested unsafe negative integer",
			params:  map[string]json.RawMessage{"extra": json.RawMessage(`{"ids":[-9007199254740992]}`)},
			wantErr: "safe integer range",
		},
		{
			name:    "unsafe integer in exponent notation",
			params:  map[string]json.RawMessage{"seed": json.RawMessage(`1e20`)},
			wantErr: "safe integer range",
		},
		{
			name:    "overflow float",
			params:  map[string]json.RawMessage{"temp": json.RawMessage(`1e309`)},
			wantErr: "must be finite",
		},
		{
			name:    "invalid json",
			params:  map[string]json.RawMessage{"temp": json.RawMessage(`{bad`)},
			wantErr: "invalid JSON value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateModelDefaultParameters(tt.params)
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
