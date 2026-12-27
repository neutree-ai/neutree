package billing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/internal/routes/proxies"
	"github.com/neutree-ai/neutree/pkg/billing"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// rpcClient reaches PostgREST. A year of usage by member is a large response.
var rpcClient = &http.Client{Timeout: 5 * time.Minute}

// upstreamError is a PostgREST reply other than 200. A client error is passed
// on as is: it carries the RPC's own {code, message, hint}.
type upstreamError struct {
	status int
	body   []byte
	err    error
}

func (e *upstreamError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}

	return fmt.Sprintf("PostgREST returned status %d: %s", e.status, e.body)
}

// callRPC calls an RPC with the caller's PostgREST credentials, so the usage
// it reads is limited to the caller's.
func callRPC(c *gin.Context, baseURL, name string, params map[string]any, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, baseURL+"/rpc/"+name, bytes.NewReader(body))
	if err != nil {
		return &upstreamError{err: err}
	}

	proxies.CreatePostgrestAuthModifier(c)(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := rpcClient.Do(req)
	if err != nil {
		return &upstreamError{err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return &upstreamError{status: resp.StatusCode, body: b}
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return &upstreamError{err: fmt.Errorf("decoding %s: %w", name, err)}
	}

	return nil
}

// scopeParams are the parameters both cost RPCs take.
func scopeParams(q costQuery) map[string]any {
	p := map[string]any{}

	for k, v := range map[string]string{
		"p_workspace": q.Workspace, "p_team": q.Team, "p_org_unit": q.OrgUnit,
		"p_user_id": q.UserID, "p_service_account_id": q.ServiceAccountID,
	} {
		if v != "" {
			p[k] = v
		}
	}

	if q.Direct {
		p["p_direct"] = true
	}

	return p
}

func rpcParams(q costQuery, dimension string) map[string]any {
	p := scopeParams(q)
	p["p_start_date"], p["p_end_date"] = q.From, q.To

	for k, v := range map[string]string{
		"p_dimension":     dimension,
		"p_endpoint_type": q.EndpointType, "p_endpoint_name": q.EndpointName, "p_model": q.Model,
	} {
		if v != "" {
			p[k] = v
		}
	}

	if q.WithinDim != "" {
		p["p_within_dim"] = q.WithinDim
		p["p_within_key"] = q.WithinKey
	}

	return p
}

func fetchUsage(c *gin.Context, deps *Dependencies, q costQuery, dimension string) ([]costLine, error) {
	return fetchPage(c, deps, q, dimension, 0, nil)
}

// fetchPage reads up to limit lines after the line after; limit 0 reads all.
func fetchPage(c *gin.Context, deps *Dependencies, q costQuery, dimension string, limit int, after []string) ([]costLine, error) {
	params := rpcParams(q, dimension)
	if limit > 0 {
		params["p_limit"] = limit
	}

	if after != nil {
		params["p_after"] = after
	}

	var lines []costLine
	if err := callRPC(c, deps.StorageAccessURL, "get_cost_usage", params, &lines); err != nil {
		return nil, err
	}

	return lines, nil
}

func fetchLastUsageDate(c *gin.Context, deps *Dependencies, q costQuery) (*string, error) {
	var d *string
	if err := callRPC(c, deps.StorageAccessURL, "get_cost_last_usage_date", scopeParams(q), &d); err != nil {
		return nil, err
	}

	return d, nil
}

// pricingReader reads the billing tables; storage.Storage is one.
type pricingReader interface {
	GenericQuery(table string, selectFields string, filters []storage.Filter, result interface{}) error
}

type meteredRow struct {
	Workspace    string `json:"workspace"`
	EndpointType string `json:"endpoint_type"`
	EndpointName string `json:"endpoint_name"`
	Model        string `json:"model"`
}

type priceRow struct {
	meteredRow
	Version       int          `json:"version"`
	Currency      *string      `json:"currency"`
	Mode          *string      `json:"mode"`
	Unified       *json.Number `json:"unified"`
	Input         *json.Number `json:"input"`
	Output        *json.Number `json:"output"`
	CacheRead     *json.Number `json:"cache_read"`
	EffectiveFrom string       `json:"effective_from"`
	Enabled       bool         `json:"enabled"`
}

// loadPricing reads the switches and price versions of the workspaces in
// rows. The tables admit no API user, so this reads as the service: rows
// already hold only usage the caller may read, and a row's price is shown with
// it anyway.
func loadPricing(st pricingReader, rows []costLine) (*pricing, error) {
	p := &pricing{meter: billing.Meter{}, prices: map[billing.Target][]billing.Price{}}

	seen := map[string]bool{}

	var quoted []string

	for _, r := range rows {
		if !seen[r.Workspace] {
			seen[r.Workspace] = true

			quoted = append(quoted, `"`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(r.Workspace)+`"`)
		}
	}

	if len(quoted) == 0 {
		return p, nil
	}

	sort.Strings(quoted)
	inWorkspaces := storage.Filter{Column: "workspace", Operator: "in", Value: "(" + strings.Join(quoted, ",") + ")"}

	var metered []meteredRow
	if err := st.GenericQuery("billing_metered_targets", "workspace,endpoint_type,endpoint_name,model",
		[]storage.Filter{inWorkspaces, {Column: "enabled", Operator: "is", Value: "true"}}, &metered); err != nil {
		return nil, fmt.Errorf("reading metered targets: %w", err)
	}

	for _, m := range metered {
		p.meter[m.target()] = true
	}

	var versions []priceRow
	if err := st.GenericQuery("billing_price_versions",
		"workspace,endpoint_type,endpoint_name,model,version,currency,mode,unified,input,output,cache_read,effective_from,enabled",
		[]storage.Filter{inWorkspaces}, &versions); err != nil {
		return nil, fmt.Errorf("reading price versions: %w", err)
	}

	for _, v := range versions {
		price, err := v.price()
		if err != nil {
			return nil, fmt.Errorf("price version %d: %w", v.Version, err)
		}

		p.prices[price.Target] = append(p.prices[price.Target], price)
	}

	return p, nil
}

func (m meteredRow) target() billing.Target {
	return billing.Target{Workspace: m.Workspace, EndpointType: m.EndpointType, EndpointName: m.EndpointName, Model: m.Model}
}

func (v priceRow) price() (billing.Price, error) {
	from, err := time.Parse(dateLayout, v.EffectiveFrom)
	if err != nil {
		return billing.Price{}, err
	}

	p := billing.Price{Target: v.target(), EffectiveFrom: from, Enabled: v.Enabled, Version: v.Version}
	if v.Currency != nil {
		p.Currency = *v.Currency
	}

	if v.Mode != nil {
		p.Mode = billing.Mode(*v.Mode)
	}

	for _, f := range []struct {
		in  *json.Number
		out **big.Rat
	}{{v.Unified, &p.Unified}, {v.Input, &p.Input}, {v.Output, &p.Output}, {v.CacheRead, &p.CacheRead}} {
		if f.in == nil {
			continue
		}

		r, ok := new(big.Rat).SetString(f.in.String()) //nolint:gosec // G113 is fixed since Go 1.17.7; go.mod requires 1.23
		if !ok {
			return billing.Price{}, fmt.Errorf("bad price %q", f.in.String())
		}

		*f.out = r
	}

	return p, nil
}
