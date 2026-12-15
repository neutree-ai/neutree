package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	modelsPath          = "/v1/models"
	anthropicModelsPath = "/anthropic/v1/models"
)

// IsDirectModelList identifies authenticated discovery requests in direct mode.
func (rc *RequestContext) IsDirectModelList() bool {
	if rc.APIKey == nil || rc.Request.Method != http.MethodGet {
		return false
	}

	path := strings.TrimSuffix(rc.PathSuffix, "/")

	return path == modelsPath || path == anthropicModelsPath
}

func writeModelList(w http.ResponseWriter, route state.Route, key *state.APIKey, anthropic bool) error {
	data := make([]Record, 0, len(route.ModelRoutes))

	for _, r := range route.ModelRoutes {
		if !key.PermitsModel(route, r.Model) {
			continue
		}

		if anthropic {
			data = append(data, Record{"id": r.Model, "type": "model", "display_name": r.Model, "created_at": "2025-01-01T00:00:00Z"})
		} else {
			data = append(data, Record{"id": r.Model, "object": "model", "owned_by": "external-endpoint", "created": 0})
		}
	}

	page := Record{"data": data}
	if anthropic {
		page["has_more"] = false
		if len(data) > 0 {
			page["first_id"], page["last_id"] = data[0]["id"], data[len(data)-1]["id"]
		}
	} else {
		page["object"] = "list"
	}

	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", jsonMediaType)

	return json.NewEncoder(w).Encode(page)
}

// Keep provider-specific metadata and unknown JSON numbers intact when rewriting an IE list.
func (rc *RequestContext) filterModelList(resp *http.Response, reader io.Reader) ([]byte, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("incomplete upstream model list")
	}

	body, err := readBounded(reader, 16<<20)
	if err != nil {
		return nil, err
	}

	resp.Header.Del("Content-Length")
	resp.Header.Del("ETag")
	resp.Header.Set("Cache-Control", "private, no-store")
	resp.Header.Set("Content-Type", jsonMediaType)

	var page map[string]json.RawMessage

	var entries []json.RawMessage
	if json.Unmarshal(body, &page) != nil || json.Unmarshal(page["data"], &entries) != nil || entries == nil {
		return nil, errors.New("invalid upstream model list")
	}

	route := rc.Config.Routes[rc.RouteKey]
	visible := entries[:0]
	var first, last string

	for _, entry := range entries {
		var model struct{ ID string }
		if json.Unmarshal(entry, &model) != nil || model.ID == "" || !rc.APIKey.PermitsModel(route, model.ID) {
			continue
		}

		if len(visible) == 0 {
			first = model.ID
		}

		last = model.ID

		visible = append(visible, entry)
	}

	page["data"], _ = json.Marshal(visible)
	if strings.TrimSuffix(rc.PathSuffix, "/") == anthropicModelsPath || page["has_more"] != nil || page["first_id"] != nil || page["last_id"] != nil {
		delete(page, "first_id")
		delete(page, "last_id")

		if len(visible) > 0 {
			page["first_id"], _ = json.Marshal(first)
			page["last_id"], _ = json.Marshal(last)
		}
	}

	return json.Marshal(page)
}
