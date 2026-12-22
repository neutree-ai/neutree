// Package billing turns token usage into money. It is a pure library: no
// database, no HTTP. Callers load usage rows, the metered targets and the
// price versions, then ask for a cost per row.
//
// Two layers decide the result:
//  1. Metering: is this target (endpoint type + endpoint + model) metered?
//  2. Pricing: which price version applies on the usage date?
//
// A row has a cost only when both layers say yes.
package billing

import (
	"math/big"
	"time"
)

// Mode is how a price turns tokens into money.
type Mode string

const (
	// ModeUnified prices total tokens with one unit price.
	ModeUnified Mode = "unified"
	// ModeSplit prices input and output separately, with an optional cache-hit price.
	ModeSplit Mode = "split"
)

// Target is the finest pricing unit.
type Target struct {
	Workspace    string
	EndpointType string // "endpoint" or "external-endpoint"
	EndpointName string
	Model        string
}

// Price is one version of a target's price. Prices are per million tokens.
// A new version supersedes the old one from EffectiveFrom (a date); old
// versions are kept.
type Price struct {
	Target        Target
	Currency      string
	Mode          Mode
	Unified       *big.Rat // ModeUnified
	Input         *big.Rat // ModeSplit
	Output        *big.Rat // ModeSplit
	CacheRead     *big.Rat // ModeSplit, optional. Replaces Input for cache-hit tokens.
	EffectiveFrom time.Time
	// Enabled is false for a version that disables pricing; it has no
	// Currency, Mode or prices.
	Enabled bool
	// Version counts from 1 within a target. Of versions that share an
	// EffectiveFrom the higher wins.
	Version int
}

// Usage is one ledger row (one day of one target).
type Usage struct {
	Date             time.Time
	Target           Target
	TotalTokens      int64
	PromptTokens     int64 // includes cache-hit tokens
	CompletionTokens int64
	// CacheReadTokens is nil when the upstream did not report it.
	CacheReadTokens *int64
}

// Status says why a row has, or lacks, a cost.
type Status string

const (
	StatusPriced     Status = "priced"
	StatusNotMetered Status = "not_metered"
	StatusUnpriced   Status = "unpriced"
)

// Cost is the result for one usage row.
type Cost struct {
	Status   Status
	Amount   *big.Rat // nil unless StatusPriced
	Currency string
	// Degraded is set when cache pricing was on but the cache-hit count was
	// missing or inconsistent, so all input was priced at the input price.
	Degraded bool
	// Price is the version used; nil unless StatusPriced.
	Price *Price
	// Parts splits Amount for ModeSplit. Nil for unified prices and unpriced rows.
	Parts *Parts
}

// Parts is the split-mode breakdown of Cost.Amount: Input + CacheRead + Output.
// InputTokens are the input tokens priced at the input price (cache misses,
// or all input when Degraded); CacheTokens are priced at the cache-hit price.
type Parts struct {
	Input, CacheRead, Output               *big.Rat
	InputTokens, CacheTokens, OutputTokens int64
}

// Meter is the set of metered targets.
type Meter map[Target]bool

var million = big.NewRat(1_000_000, 1)

// Resolve returns the price in force for target on date, or nil. The version
// with the latest EffectiveFrom not after date wins. If that version is
// disabled, the target is unpriced.
func Resolve(prices []Price, target Target, date time.Time) *Price {
	day := truncateDay(date)
	var best *Price

	for i := range prices {
		p := &prices[i]
		if p.Target != target || truncateDay(p.EffectiveFrom).After(day) {
			continue
		}

		if best == nil || newer(p, best) {
			best = p
		}
	}

	if best == nil || !best.Enabled {
		return nil
	}

	return best
}

func newer(a, b *Price) bool {
	ad, bd := truncateDay(a.EffectiveFrom), truncateDay(b.EffectiveFrom)
	if !ad.Equal(bd) {
		return ad.After(bd)
	}

	return a.Version > b.Version
}

func truncateDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Compute prices one usage row.
func Compute(meter Meter, prices []Price, u Usage) Cost {
	if !meter[u.Target] {
		return Cost{Status: StatusNotMetered}
	}

	p := Resolve(prices, u.Target, u.Date)
	if p == nil {
		return Cost{Status: StatusUnpriced}
	}

	c := Cost{Status: StatusPriced, Currency: p.Currency, Price: p}
	if p.Mode == ModeUnified {
		c.Amount = perMillion(u.TotalTokens, p.Unified)
		return c
	}

	missTokens := u.PromptTokens
	var hitTokens int64

	if p.CacheRead != nil {
		switch {
		case u.CacheReadTokens == nil || *u.CacheReadTokens < 0 || *u.CacheReadTokens > u.PromptTokens:
			c.Degraded = true
		default:
			hitTokens = *u.CacheReadTokens
			missTokens = u.PromptTokens - hitTokens
		}
	}

	in := perMillion(missTokens, p.Input)
	out := perMillion(u.CompletionTokens, p.Output)

	hit := new(big.Rat)
	if hitTokens > 0 {
		hit = perMillion(hitTokens, p.CacheRead)
	}

	amount := new(big.Rat).Add(in, out)
	amount.Add(amount, hit)
	c.Amount = amount
	c.Parts = &Parts{Input: in, CacheRead: hit, Output: out,
		InputTokens: missTokens, CacheTokens: hitTokens, OutputTokens: u.CompletionTokens}

	return c
}

func perMillion(tokens int64, price *big.Rat) *big.Rat {
	r := new(big.Rat).SetInt64(tokens)
	r.Quo(r, million)

	return r.Mul(r, price)
}

// Summary adds up costs. Money is summed per currency; currencies are never
// converted.
type Summary struct {
	ByCurrency map[string]*big.Rat
	Unpriced   int // metered rows with no price
	NotMetered int
	Degraded   int
}

// Summarize adds up costs.
func Summarize(costs []Cost) Summary {
	s := Summary{ByCurrency: map[string]*big.Rat{}}

	for _, c := range costs {
		switch c.Status {
		case StatusNotMetered:
			s.NotMetered++
		case StatusUnpriced:
			s.Unpriced++
		case StatusPriced:
			sum, ok := s.ByCurrency[c.Currency]
			if !ok {
				sum = new(big.Rat)
				s.ByCurrency[c.Currency] = sum
			}

			sum.Add(sum, c.Amount)

			if c.Degraded {
				s.Degraded++
			}
		}
	}

	return s
}

// Money formats an amount rounded half away from zero to the given decimals.
func Money(r *big.Rat, decimals int) string {
	return r.FloatString(decimals)
}

// MustRat parses a decimal such as "4" or "0.25". It panics on bad input and
// is meant for tests and fixtures.
func MustRat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s) //nolint:gosec // G113 is fixed since Go 1.17.7; go.mod requires 1.23
	if !ok {
		panic("billing: bad decimal " + s)
	}

	return r
}
