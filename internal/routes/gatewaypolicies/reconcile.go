package gatewaypolicies

import (
	"encoding/json"

	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/pkg/storage"
)

// Reconcile recompiles every stored intent before the API starts serving traffic.
// The RPC locks the matching intent before replacing its compiled policy, so a
// concurrent PUT cannot publish an older compiled result.
func Reconcile(store storage.Storage, builtinBaseURL string) error {
	if err := ValidateBuiltinBaseURL(builtinBaseURL); err != nil {
		return err
	}

	var policies []struct {
		policyMetadata
		Chain json.RawMessage `json:"chain"`
	}

	if err := store.GenericQuery(table, "*", nil, &policies); err != nil {
		return err
	}

	// Keep the last projection of incompatible intents. Neither the raw row
	// nor decoder errors are safe to log because policies can contain credentials.
	for _, policy := range policies {
		var chain apiChain[intentItem]
		if err := json.Unmarshal(policy.Chain, &chain); err != nil {
			klog.Errorf("Skipping gateway policy %d: cannot decode intent", policy.ID)
			continue
		}

		_, compiled, err := NormalizeAndCompile(builtinBaseURL, policy.Key(), chain)
		if err != nil {
			klog.Errorf("Skipping gateway policy %d: cannot compile intent", policy.ID)
			continue
		}

		params := policy.Params()
		params["p_expected_chain"] = policy.Chain
		params["p_compiled_chain"] = compiled

		var applied bool
		if err := store.CallDatabaseFunction("reconcile_gateway_policy", params, &applied); err != nil {
			return err
		}
	}

	return nil
}
