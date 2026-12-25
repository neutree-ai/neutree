package gateway

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/supabase-community/postgrest-go"

	"github.com/neutree-ai/neutree/internal/icp/delta"
	"github.com/neutree-ai/neutree/internal/icp/event"
)

type deltaWireRecord struct {
	Resource string          `json:"resource"`
	Key      string          `json:"key"`
	Op       string          `json:"op"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

type PostgrestDeltaWriter struct {
	client *postgrest.Client
}

type noopDeltaWriter struct{}

func (noopDeltaWriter) Append(context.Context, []event.Event) (int64, error) { return 0, nil }

func NewPostgrestDeltaWriter(url, serviceToken string) (DeltaWriter, error) {
	if url == "" {
		return noopDeltaWriter{}, nil
	}

	client := postgrest.NewClient(url, "api", nil)
	if client.ClientError != nil {
		return nil, client.ClientError
	}

	client.SetAuthToken(serviceToken)

	return &PostgrestDeltaWriter{client: client}, nil
}

func (w *PostgrestDeltaWriter) Append(ctx context.Context, events []event.Event) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}

	records := make([]deltaWireRecord, 0, len(events))

	for _, e := range events {
		r, err := delta.FromEvent(e)
		if err != nil {
			return 0, err
		}

		records = append(records, deltaWireRecord{
			Resource: r.Resource,
			Key:      r.Key,
			Op:       r.Op,
			Payload:  r.Payload,
		})
	}

	body, _, err := w.client.From("rpc/append_gateway_config_deltas").Insert(
		map[string]any{"p_deltas": records}, false, "", "", "",
	).ExecuteWithContext(ctx)
	if err != nil {
		return 0, err
	}

	if len(body) == 0 || string(body) == "null" {
		return 0, nil
	}

	var rev int64
	if err := json.Unmarshal(body, &rev); err != nil {
		return 0, fmt.Errorf("decode append_gateway_config_deltas response: %w", err)
	}

	return rev, nil
}
