// Package calloutbuiltin serves stateless built-in policies. Define each policy in its
// own file as a func(callout.Request) (callout.Response, error) and register it in Handler.
package calloutbuiltin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
)

const trueValue = "true"

// Handler serves the stateless built-in policy endpoints.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc(pathHeaderModifier, endpoint(headerModifier))
	mux.HandleFunc(pathSystemPrompt, endpoint(systemPrompt))
	mux.HandleFunc(pathContentGuardrail, endpoint(contentGuardrail))

	return mux
}

func healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	w.WriteHeader(http.StatusOK)
}

type evaluator func(callout.Request) (callout.Response, error)

func endpoint(evaluate evaluator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var request callout.Request

		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if request.APIVersion != "v1" {
			http.Error(w, "api_version must be v1", http.StatusBadRequest)
			return
		}

		response, err := evaluate(request)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}
}

func decodeParams(raw json.RawMessage, target any) error {
	if len(raw) == 0 {
		return errors.New("params are required")
	}

	if !utf8.Valid(raw) {
		return errors.New("params must be valid UTF-8")
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()

	return decoder.Decode(target)
}

func validText(value string, limit int) bool {
	return len(value) <= limit && utf8.ValidString(value) && strings.TrimSpace(value) != ""
}

func allowTags(tags map[string]string, values map[string]any) callout.Response {
	mutations := make(map[string]json.RawMessage, len(values)+1)

	for key, value := range values {
		mutations[key], _ = json.Marshal(value)
	}

	mutations["audit_tags"], _ = json.Marshal(tags)

	return callout.Response{Decision: "allow", Mutations: mutations}
}
