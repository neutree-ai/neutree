package gatewaypolicies

import "github.com/neutree-ai/neutree/pkg/storage"

// Reconcile recompiles every stored intent before the API starts serving traffic.
// The RPC compares the expected intent while holding the shared delta lock, so a
// concurrent PUT cannot publish an older compiled result.
func Reconcile(store storage.Storage, builtinBaseURL string) error {
	if err := ValidateBuiltinBaseURL(builtinBaseURL); err != nil {
		return err
	}

	var policies []GatewayPolicy
	if err := store.GenericQuery(table, "*", nil, &policies); err != nil {
		return err
	}

	for _, policy := range policies {
		_, compiled, err := NormalizeAndCompile(builtinBaseURL, policy.Chain)
		if err != nil {
			return err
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
