package proxy

import (
	"encoding/json"
	"net/http"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	modelsPath          = "/v1/models"
	anthropicModelsPath = "/anthropic/v1/models"
)

func writeModelList(w http.ResponseWriter, routes []state.ModelRoute, anthropic bool) error {
	data := make([]Record, 0, len(routes))

	for _, r := range routes {
		if anthropic {
			data = append(data, Record{"id": r.Model, "type": "model", "display_name": r.Model, "created_at": "2025-01-01T00:00:00Z"})
		} else {
			data = append(data, Record{"id": r.Model, "object": "model", "owned_by": "external-endpoint", "created": 0})
		}
	}

	page := Record{"data": data}
	if anthropic {
		page["has_more"] = false
		if len(routes) > 0 {
			page["first_id"], page["last_id"] = routes[0].Model, routes[len(routes)-1].Model
		}
	} else {
		page["object"] = "list"
	}

	w.Header().Set("Content-Type", jsonMediaType)

	return json.NewEncoder(w).Encode(page)
}
