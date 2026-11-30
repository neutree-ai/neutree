package client

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// CostService reads costs from /api/v1/billing/cost. The API server prices
// usage there; the caller sees the costs of the usage it may read.
type CostService struct {
	client *Client
}

// NewCostService creates a new cost service.
func NewCostService(client *Client) *CostService {
	return &CostService{client: client}
}

// Cost dimensions. A drill-down (WithinDim) uses the same names.
const (
	CostDimModel       = "model"
	CostDimEndpoint    = "endpoint"
	CostDimUser        = "user"
	CostDimApplication = "application"
	CostDimTeam        = "team"
	CostDimDepartment  = "department"
	CostDimDate        = "date"
)

// CostDimensions lists the dimensions in display order.
var CostDimensions = []string{
	CostDimModel, CostDimEndpoint, CostDimUser, CostDimApplication, CostDimTeam, CostDimDepartment, CostDimDate,
}

// Dimension keys of the groups that have no member, application, Team or
// department of their own. Names and ids never start with '_'.
const (
	CostKeyNone        = "_none"
	CostKeyApplication = "_app"
)

// Cost row statuses.
const (
	CostStatusPriced     = "priced"
	CostStatusUnpriced   = "unpriced"
	CostStatusNotMetered = "not_metered"
)

// CostQuery selects the usage to price. From and To are YYYY-MM-DD,
// inclusive. An empty Workspace reads every workspace the caller may read.
type CostQuery struct {
	Workspace string
	From      string
	To        string
	// Dimension adds a key of that dimension to each row; empty adds none.
	Dimension string
	// WithinDim and WithinKey keep the usage with that key (a drill-down).
	// WithinKey may be empty when WithinDim is set: some keys are empty.
	WithinDim    string
	WithinKey    string
	EndpointType string
	EndpointName string
	Model        string
	// Limit and Cursor page the detail: Cursor is the NextCursor of the page
	// before. Limit 0 is the server's default.
	Limit  int
	Cursor string
}

// Detail page sizes.
const (
	CostDetailDefaultLimit = 1000
	CostDetailMaxLimit     = 10000
)

// Values encodes the query as URL parameters.
func (q CostQuery) Values() url.Values {
	v := url.Values{}
	v.Set("from", q.From)
	v.Set("to", q.To)

	for k, s := range map[string]string{
		"workspace": q.Workspace, "dimension": q.Dimension,
		"endpoint_type": q.EndpointType, "endpoint_name": q.EndpointName, "model": q.Model,
	} {
		if s != "" {
			v.Set(k, s)
		}
	}

	if q.WithinDim != "" {
		v.Set("within_dim", q.WithinDim)
		v.Set("within_key", q.WithinKey)
	}

	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}

	if q.Cursor != "" {
		v.Set("cursor", q.Cursor)
	}

	return v
}

// CostScope echoes the query a response answers.
type CostScope struct {
	Workspace string `json:"workspace"`
	From      string `json:"from"`
	To        string `json:"to"`
	Dimension string `json:"dimension"`
	WithinDim string `json:"within_dim"`
	WithinKey string `json:"within_key"`
}

// CostTotals adds up priced usage. Amounts are per currency, never
// converted, as decimal strings with 8 decimals.
type CostTotals struct {
	Amounts          map[string]string `json:"amounts"`
	Tokens           int64             `json:"tokens"`
	PricedTokens     int64             `json:"priced_tokens"`
	UnpricedTokens   int64             `json:"unpriced_tokens"`
	NotMeteredTokens int64             `json:"not_metered_tokens"`
	// DegradedRows are ledger rows priced without the cache price because
	// their cache-hit count was missing or above the prompt count.
	DegradedRows int64 `json:"degraded_rows"`
	LedgerRows   int64 `json:"ledger_rows"`
}

// CostSummaryRow is one key of the summary dimension.
type CostSummaryRow struct {
	Key   string `json:"key"`
	Label string `json:"label,omitempty"`
	CostTotals
}

// CostSummaryResponse is GET /api/v1/billing/cost.
type CostSummaryResponse struct {
	CostScope
	Total CostTotals `json:"total"`
	// LastUsageDate is the last day with readable usage, set only when the
	// range has none.
	LastUsageDate *string          `json:"last_usage_date"`
	Rows          []CostSummaryRow `json:"rows"`
}

// CostPrice is the price version a detail row was priced with. Prices are
// per million tokens.
type CostPrice struct {
	Version       int    `json:"version"`
	Mode          string `json:"mode"`
	Currency      string `json:"currency"`
	Unified       string `json:"unified,omitempty"`
	Input         string `json:"input,omitempty"`
	Output        string `json:"output,omitempty"`
	CacheRead     string `json:"cache_read,omitempty"`
	EffectiveFrom string `json:"effective_from"`
}

// CostDetailRow is one day of one target (and one dimension key, if asked).
// InputTokens are prompt tokens that missed the cache, CacheTokens the
// reported cache hits; without a cache price the hits are priced at the input
// price, inside InputAmount. The amount parts are set for split prices only.
type CostDetailRow struct {
	Date         string     `json:"date"`
	Workspace    string     `json:"workspace"`
	EndpointType string     `json:"endpoint_type"`
	EndpointName string     `json:"endpoint_name"`
	Model        string     `json:"model"`
	DimKey       string     `json:"dim_key"`
	DimLabel     string     `json:"dim_label,omitempty"`
	Status       string     `json:"status"`
	LedgerRows   int64      `json:"ledger_rows"`
	DegradedRows int64      `json:"degraded_rows"`
	TotalTokens  int64      `json:"total_tokens"`
	InputTokens  int64      `json:"input_tokens"`
	CacheTokens  int64      `json:"cache_tokens"`
	OutputTokens int64      `json:"output_tokens"`
	Price        *CostPrice `json:"price,omitempty"`
	InputAmount  string     `json:"input_amount,omitempty"`
	CacheAmount  string     `json:"cache_amount,omitempty"`
	OutputAmount string     `json:"output_amount,omitempty"`
	Amount       string     `json:"amount,omitempty"`
}

// CostDetailResponse is one page of GET /api/v1/billing/cost/detail, in
// line order: date, workspace, endpoint type, endpoint name, model, key.
// Total and LastUsageDate cover the whole query and come with the first page
// (no cursor) only.
type CostDetailResponse struct {
	CostScope
	Total         *CostTotals     `json:"total,omitempty"`
	LastUsageDate *string         `json:"last_usage_date"`
	Rows          []CostDetailRow `json:"rows"`
	// NextCursor fetches the next page; empty on the last one.
	NextCursor string `json:"next_cursor,omitempty"`
}

// Detail returns one page of the detail rows of q.
func (s *CostService) Detail(q CostQuery) (*CostDetailResponse, error) {
	reqURL := fmt.Sprintf("%s/api/v1/billing/cost/detail?%s", s.client.baseURL, q.Values().Encode())

	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := s.client.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("server returned status %d: %s", resp.StatusCode, string(body))
	}

	var out CostDetailResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}

	return &out, nil
}
