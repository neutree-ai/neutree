package options

import "testing"

func TestNewAPIOptionsAllowsUnconfiguredBuiltinService(t *testing.T) {
	if options := NewAPIOptions(); options.CalloutBuiltinBaseURL != "" {
		t.Fatalf("default builtin base URL = %q, want empty", options.CalloutBuiltinBaseURL)
	}
	if err := NewAPIOptions().Validate(); err != nil {
		t.Fatalf("default API options rejected without builtin service: %v", err)
	}
}
