// Package costcsv defines the CSV layout of a cost detail export. The CLI
// export and the server's export endpoint both render rows with it, so the
// two outputs keep the same columns.
package costcsv

import (
	"strconv"

	"github.com/neutree-ai/neutree/pkg/client"
)

// Header lists the detail columns in the order Row emits them.
var Header = []string{
	"date", "workspace", "endpoint_type", "endpoint_name", "model", "dim_key", "dim_label",
	"status", "ledger_rows", "degraded_rows",
	"total_tokens", "input_tokens", "cache_tokens", "output_tokens",
	"price_version", "mode", "currency", "unified_price", "input_price", "output_price", "cache_read_price",
	"price_effective_from",
	"input_amount", "cache_amount", "output_amount", "amount",
}

// Row renders a detail row. Price and amount columns are empty for rows that
// are unpriced or not metered.
func Row(r client.CostDetailRow) []string {
	var version, mode, currency, unified, input, output, cacheRead, from string
	if p := r.Price; p != nil {
		version, mode, currency = strconv.Itoa(p.Version), p.Mode, p.Currency
		unified, input, output, cacheRead, from = p.Unified, p.Input, p.Output, p.CacheRead, p.EffectiveFrom
	}

	return []string{
		r.Date, r.Workspace, r.EndpointType, r.EndpointName, r.Model, r.DimKey, r.DimLabel,
		r.Status, itoa(r.LedgerRows), itoa(r.DegradedRows),
		itoa(r.TotalTokens), itoa(r.InputTokens), itoa(r.CacheTokens), itoa(r.OutputTokens),
		version, mode, currency, unified, input, output, cacheRead, from,
		r.InputAmount, r.CacheAmount, r.OutputAmount, r.Amount,
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
