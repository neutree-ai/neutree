package gatewaypolicies

import (
	"encoding/json"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestIntentItemStrictDecode(t *testing.T) {
	var item intentItem
	if err := json.Unmarshal([]byte(`{"id":"p","url":"http://policy","unknown":true}`), &item); err == nil {
		t.Fatal("accepted unknown policy item field")
	}
}

func TestIntentItemRejectsCaseFoldedFieldNames(t *testing.T) {
	for _, key := range []string{"Has_Credential", "ha\u017f_credential"} {
		var item intentItem
		if err := json.Unmarshal([]byte(`{"id":"p","url":"http://policy","`+key+`":true}`), &item); err == nil {
			t.Fatalf("accepted non-lowercase ASCII field %q", key)
		}
	}

	item := intentItem{PolicyItem: state.PolicyItem{ID: "p", URL: "http://policy"}, HasCredential: true}
	normalized, _, err := normalizeChain(apiChain[intentItem]{Request: []intentItem{item}})
	if err != nil {
		t.Fatal(err)
	}
	if normalized.Request[0].HasCredential {
		t.Fatal("custom write retained has_credential")
	}
}

func TestNormalizeRejectsRuntimeIncompatibleCustomFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage string
		item  intentItem
	}{
		{name: "forbidden forward header", stage: state.StageRequest, item: intentItem{PolicyItem: state.PolicyItem{ID: "p", URL: "http://policy", ForwardHeaders: []string{"Authorization"}}}},
		{name: "forbidden write header", stage: state.StageRequest, item: intentItem{PolicyItem: state.PolicyItem{ID: "p", URL: "http://policy", WriteHeaders: []string{"Content-Length"}}}},
		{name: "write header on response", stage: state.StageResponse, item: intentItem{PolicyItem: state.PolicyItem{ID: "p", URL: "http://policy", WriteHeaders: []string{"X-Team"}}}},
		{name: "empty hostname", stage: state.StageRequest, item: intentItem{PolicyItem: state.PolicyItem{ID: "p", URL: "http://:8080/hook"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := apiChain[intentItem]{}
			switch tc.stage {
			case state.StageRequest:
				chain.Request = []intentItem{tc.item}
			case state.StageResponse:
				chain.Response = []intentItem{tc.item}
			}
			if _, _, err := NormalizeAndCompile("", "global", chain); err == nil {
				t.Fatal("accepted runtime-incompatible policy")
			}
		})
	}
}

func TestNormalizeClearsNullParams(t *testing.T) {
	var item intentItem
	if err := json.Unmarshal([]byte(`{"id":"p","url":"http://policy","params":null}`), &item); err != nil {
		t.Fatal(err)
	}
	if item.Params != nil {
		t.Fatalf("params null decoded as %q", item.Params)
	}
}

func TestNormalizeRejectsOversizedRevisionAndBuffer(t *testing.T) {
	longRevision := make([]byte, 129)
	for i := range longRevision {
		longRevision[i] = 'x'
	}
	for _, chain := range []apiChain[intentItem]{
		{Request: []intentItem{{PolicyItem: state.PolicyItem{ID: "p", URL: "http://policy", RequiredRevision: string(longRevision)}}}},
		{ResponseStream: []intentItem{{PolicyItem: state.PolicyItem{ID: "p", URL: "http://policy", HoldbackBytes: 8, MaxBufferBytes: 8}}}},
	} {
		if _, _, err := NormalizeAndCompile("", "global", chain); err == nil {
			t.Fatal("accepted invalid limits")
		}
	}
}
