package billing

import (
	"cmp"
	"maps"
	"math/big"
	"slices"
	"sort"
	"time"

	"github.com/neutree-ai/neutree/pkg/billing"
	"github.com/neutree-ai/neutree/pkg/client"
)

const (
	dateLayout = "2006-01-02"
	// amountDecimals is the precision of summed amounts; the UI rounds further.
	amountDecimals = 8
)

// costLine is one row of api.get_cost_usage: one day, target and dimension
// key. The bad_cache part is included in the totals.
type costLine struct {
	Date                     string  `json:"date"`
	Workspace                string  `json:"workspace"`
	EndpointType             string  `json:"endpoint_type"`
	EndpointName             string  `json:"endpoint_name"`
	Model                    string  `json:"model"`
	DimKey                   *string `json:"dim_key"`
	DimLabel                 *string `json:"dim_label"`
	LedgerRows               int64   `json:"ledger_rows"`
	TotalTokens              int64   `json:"total_tokens"`
	PromptTokens             int64   `json:"prompt_tokens"`
	CompletionTokens         int64   `json:"completion_tokens"`
	CacheReadTokens          *int64  `json:"cache_read_tokens"`
	BadCacheRows             int64   `json:"bad_cache_rows"`
	BadCacheTotalTokens      int64   `json:"bad_cache_total_tokens"`
	BadCachePromptTokens     int64   `json:"bad_cache_prompt_tokens"`
	BadCacheCompletionTokens int64   `json:"bad_cache_completion_tokens"`
}

// usageRow is the part of a line whose ledger rows all have a usable cache
// count (CacheValid), or all lack one.
type usageRow struct {
	Date, Workspace, EndpointType, EndpointName, Model string
	DimKey, DimLabel                                   *string
	CacheValid                                         bool
	LedgerRows                                         int64
	TotalTokens, PromptTokens, CompletionTokens        int64
	CacheReadTokens                                    *int64
}

// parts splits a line into its rows with and without a usable cache count.
func (l costLine) parts() []usageRow {
	base := usageRow{Date: l.Date, Workspace: l.Workspace, EndpointType: l.EndpointType,
		EndpointName: l.EndpointName, Model: l.Model, DimKey: l.DimKey, DimLabel: l.DimLabel}

	var out []usageRow

	if good := l.LedgerRows - l.BadCacheRows; good > 0 {
		r := base
		r.CacheValid, r.LedgerRows, r.CacheReadTokens = true, good, l.CacheReadTokens
		r.TotalTokens = l.TotalTokens - l.BadCacheTotalTokens
		r.PromptTokens = l.PromptTokens - l.BadCachePromptTokens
		r.CompletionTokens = l.CompletionTokens - l.BadCacheCompletionTokens
		out = append(out, r)
	}

	if l.BadCacheRows > 0 {
		r := base
		r.LedgerRows, r.TotalTokens = l.BadCacheRows, l.BadCacheTotalTokens
		r.PromptTokens, r.CompletionTokens = l.BadCachePromptTokens, l.BadCacheCompletionTokens
		out = append(out, r)
	}

	return out
}

func (r usageRow) target() billing.Target {
	return billing.Target{Workspace: r.Workspace, EndpointType: r.EndpointType, EndpointName: r.EndpointName, Model: r.Model}
}

func (r usageRow) key() string {
	if r.DimKey == nil {
		return ""
	}

	return *r.DimKey
}

func (r usageRow) label() string {
	if r.DimLabel == nil {
		return ""
	}

	return *r.DimLabel
}

// cacheHits are the reported cache hits of a row whose count is usable.
func (r usageRow) cacheHits() int64 {
	if !r.CacheValid || r.CacheReadTokens == nil {
		return 0
	}

	return *r.CacheReadTokens
}

// pricing is the metering and price configuration of the queried workspaces.
type pricing struct {
	meter  billing.Meter
	prices map[billing.Target][]billing.Price
}

// cost prices a row. Rows are sums of ledger rows that all have a usable
// cache count or all lack one, and pricing is linear, so the sum prices as
// the ledger rows would one by one.
func (p *pricing) cost(r usageRow) (billing.Cost, error) {
	d, err := time.Parse(dateLayout, r.Date)
	if err != nil {
		return billing.Cost{}, err
	}

	u := billing.Usage{
		Date: d, Target: r.target(),
		TotalTokens: r.TotalTokens, PromptTokens: r.PromptTokens, CompletionTokens: r.CompletionTokens,
	}
	if r.CacheValid {
		u.CacheReadTokens = r.CacheReadTokens
	}

	return billing.Compute(p.meter, p.prices[u.Target], u), nil
}

// totals accumulates client.CostTotals with exact amounts.
type totals struct {
	amounts                              map[string]*big.Rat
	tokens, priced, unpriced, notMetered int64
	degraded, ledgerRows                 int64
}

func (t *totals) add(r usageRow, c billing.Cost) {
	t.ledgerRows += r.LedgerRows
	t.tokens += r.TotalTokens

	switch c.Status {
	case billing.StatusNotMetered:
		t.notMetered += r.TotalTokens
	case billing.StatusUnpriced:
		t.unpriced += r.TotalTokens
	case billing.StatusPriced:
		t.priced += r.TotalTokens
		if t.amounts == nil {
			t.amounts = map[string]*big.Rat{}
		}

		t.amounts[c.Currency] = addRat(t.amounts[c.Currency], c.Amount)

		if c.Degraded {
			t.degraded += r.LedgerRows
		}
	}
}

func (t *totals) out() client.CostTotals {
	amounts := make(map[string]string, len(t.amounts))
	for cur, v := range t.amounts {
		amounts[cur] = billing.Money(v, amountDecimals)
	}

	return client.CostTotals{
		Amounts: amounts, Tokens: t.tokens, PricedTokens: t.priced, UnpricedTokens: t.unpriced,
		NotMeteredTokens: t.notMetered, DegradedRows: t.degraded, LedgerRows: t.ledgerRows,
	}
}

// summarize returns the total of rows and one entry per dimension key, most
// tokens first.
func summarize(lines []costLine, p *pricing) (client.CostTotals, []client.CostSummaryRow, error) {
	type group struct {
		label string
		t     totals
	}

	var all totals

	groups := map[string]*group{}

	for _, r := range expand(lines) {
		c, err := p.cost(r)
		if err != nil {
			return client.CostTotals{}, nil, err
		}

		all.add(r, c)

		g, ok := groups[r.key()]
		if !ok {
			g = &group{label: r.label()}
			groups[r.key()] = g
		}

		g.t.add(r, c)
	}

	out := make([]client.CostSummaryRow, 0, len(groups))
	for k, g := range groups {
		out = append(out, client.CostSummaryRow{Key: k, Label: g.label, CostTotals: g.t.out()})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}

		return out[i].Key < out[j].Key
	})

	return all.out(), out, nil
}

// trend splits the daily cost of rows by dimension key, per currency: the top
// keys of each currency by cost, the others folded into one series.
func trend(lines []costLine, p *pricing, top int) ([]client.CostTrend, error) {
	type series struct {
		key, label string
		sum        *big.Rat
		days       map[string]*big.Rat
		others     int
	}

	currencies := map[string]map[string]*series{}

	for _, r := range expand(lines) {
		c, err := p.cost(r)
		if err != nil {
			return nil, err
		}

		if c.Status != billing.StatusPriced {
			continue
		}

		keys, ok := currencies[c.Currency]
		if !ok {
			keys = map[string]*series{}
			currencies[c.Currency] = keys
		}

		s, ok := keys[r.key()]
		if !ok {
			s = &series{key: r.key(), label: r.label(), days: map[string]*big.Rat{}}
			keys[r.key()] = s
		}

		s.sum = addRat(s.sum, c.Amount)
		s.days[r.Date] = addRat(s.days[r.Date], c.Amount)
	}

	out := make([]client.CostTrend, 0, len(currencies))

	for currency, keys := range currencies {
		ranked := slices.SortedFunc(maps.Values(keys), func(a, b *series) int {
			if n := b.sum.Cmp(a.sum); n != 0 {
				return n
			}

			return cmp.Compare(a.key, b.key)
		})

		if len(ranked) > top {
			other := &series{key: client.CostKeyOther, sum: new(big.Rat), days: map[string]*big.Rat{}, others: len(ranked) - top}

			for _, s := range ranked[top:] {
				other.sum.Add(other.sum, s.sum)

				for d, v := range s.days {
					other.days[d] = addRat(other.days[d], v)
				}
			}

			ranked = append(ranked[:top], other)
		}

		t := client.CostTrend{Currency: currency, Series: make([]client.CostTrendSeries, 0, len(ranked))}

		for _, s := range ranked {
			days := make(map[string]string, len(s.days))
			for d, v := range s.days {
				days[d] = billing.Money(v, amountDecimals)
			}

			t.Series = append(t.Series, client.CostTrendSeries{
				Key: s.key, Label: s.label, Amount: billing.Money(s.sum, amountDecimals), Days: days, OtherKeys: s.others,
			})
		}

		out = append(out, t)
	}

	slices.SortFunc(out, func(a, b client.CostTrend) int { return cmp.Compare(a.Currency, b.Currency) })

	return out, nil
}

// detail prices lines in the order they come (the RPC sorts them).
func detail(lines []costLine, p *pricing) ([]client.CostDetailRow, error) {
	out := make([]client.CostDetailRow, 0, len(lines))

	for _, l := range lines {
		row := client.CostDetailRow{
			Date: l.Date, Workspace: l.Workspace, EndpointType: l.EndpointType, EndpointName: l.EndpointName,
			Model: l.Model,
		}

		var in, cache, output, sum *big.Rat

		for _, r := range l.parts() {
			c, err := p.cost(r)
			if err != nil {
				return nil, err
			}

			// Status and price depend on the target and day only, the same for both parts.
			row.DimKey, row.DimLabel, row.Status = r.key(), r.label(), string(c.Status)
			if c.Price != nil {
				row.Price = priceOut(c.Price)
			}

			hits := r.cacheHits()
			row.LedgerRows += r.LedgerRows
			row.TotalTokens += r.TotalTokens
			row.InputTokens += r.PromptTokens - hits
			row.CacheTokens += hits
			row.OutputTokens += r.CompletionTokens

			if c.Status != billing.StatusPriced {
				continue
			}

			sum = addRat(sum, c.Amount)

			if c.Degraded {
				row.DegradedRows += r.LedgerRows
			}

			if c.Parts != nil {
				in, cache, output = addRat(in, c.Parts.Input), addRat(cache, c.Parts.CacheRead), addRat(output, c.Parts.Output)
			}
		}

		if sum != nil {
			row.Amount = billing.Money(sum, amountDecimals)
		}

		if in != nil {
			row.InputAmount = billing.Money(in, amountDecimals)
			row.CacheAmount = billing.Money(cache, amountDecimals)
			row.OutputAmount = billing.Money(output, amountDecimals)
		}

		out = append(out, row)
	}

	return out, nil
}

func expand(lines []costLine) []usageRow {
	out := make([]usageRow, 0, len(lines))
	for _, l := range lines {
		out = append(out, l.parts()...)
	}

	return out
}

func priceOut(p *billing.Price) *client.CostPrice {
	return &client.CostPrice{
		Version: p.Version, Mode: string(p.Mode), Currency: p.Currency,
		Unified: decimal(p.Unified), Input: decimal(p.Input), Output: decimal(p.Output), CacheRead: decimal(p.CacheRead),
		EffectiveFrom: p.EffectiveFrom.Format(dateLayout),
	}
}

// decimal renders a price exactly; prices come from NUMERIC, so they always
// have a finite decimal form.
func decimal(r *big.Rat) string {
	if r == nil {
		return ""
	}

	n, _ := r.FloatPrec()

	return r.FloatString(n)
}

func addRat(a, b *big.Rat) *big.Rat {
	if a == nil {
		a = new(big.Rat)
	}

	return a.Add(a, b)
}
