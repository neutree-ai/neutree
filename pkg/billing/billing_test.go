package billing

import (
	"testing"
	"time"
)

var rat = MustRat

var (
	tDeepSeek = Target{"ws", "external-endpoint", "ds", "deepseek"}
	tGLM      = Target{"ws", "external-endpoint", "glm", "glm"}
	tQwen     = Target{"ws", "endpoint", "qwen", "qwen3.6-27b"}
	d1        = time.Date(2026, 4, 12, 0, 0, 0, 0, time.UTC)
)

func i64(v int64) *int64 { return &v }

func deepseekPrice(from time.Time, version int) Price {
	return Price{Target: tDeepSeek, Currency: "CNY", Mode: ModeSplit,
		Input: rat("4"), Output: rat("12"), CacheRead: rat("1"),
		EffectiveFrom: from, Enabled: true, Version: version}
}

// PRD example: DeepSeek input 1M (300k cache hit), output 500k = 9.1.
func TestPRDExampleSplitWithCache(t *testing.T) {
	m := Meter{tDeepSeek: true}
	c := Compute(m, []Price{deepseekPrice(d1, 1)}, Usage{Date: d1, Target: tDeepSeek,
		TotalTokens: 1_500_000, PromptTokens: 1_000_000, CompletionTokens: 500_000, CacheReadTokens: i64(300_000)})
	if c.Status != StatusPriced || Money(c.Amount, 2) != "9.10" || c.Degraded {
		t.Fatalf("got %+v amount=%v", c, c.Amount)
	}
}

// PRD example: GLM unified 8/M, 2M tokens = 16.
func TestPRDExampleUnified(t *testing.T) {
	m := Meter{tGLM: true}
	p := Price{Target: tGLM, Currency: "CNY", Mode: ModeUnified, Unified: rat("8"), EffectiveFrom: d1, Enabled: true}
	c := Compute(m, []Price{p}, Usage{Date: d1, Target: tGLM, TotalTokens: 2_000_000})
	if Money(c.Amount, 2) != "16.00" {
		t.Fatalf("got %v", c.Amount)
	}
}

func TestNotMeteredNeedsNoPrice(t *testing.T) {
	c := Compute(Meter{}, nil, Usage{Date: d1, Target: tQwen, TotalTokens: 5})
	if c.Status != StatusNotMetered || c.Amount != nil {
		t.Fatalf("got %+v", c)
	}
}

func TestMeteredWithoutPriceIsUnpriced(t *testing.T) {
	c := Compute(Meter{tQwen: true}, nil, Usage{Date: d1, Target: tQwen, TotalTokens: 5})
	if c.Status != StatusUnpriced {
		t.Fatalf("got %+v", c)
	}
}

func TestNoRetroactivePricing(t *testing.T) {
	m := Meter{tDeepSeek: true}
	p := deepseekPrice(d1, 1)
	before := Usage{Date: d1.AddDate(0, 0, -1), Target: tDeepSeek, PromptTokens: 10, CompletionTokens: 10}
	if c := Compute(m, []Price{p}, before); c.Status != StatusUnpriced {
		t.Fatalf("day before effective: %+v", c)
	}
}

// A price change applies from its effective date; the old price keeps
// pricing the days before it.
func TestPriceVersionsSegmentByDay(t *testing.T) {
	m := Meter{tGLM: true}
	v1 := Price{Target: tGLM, Currency: "CNY", Mode: ModeUnified, Unified: rat("8"), EffectiveFrom: d1, Enabled: true, Version: 1}
	v2 := Price{Target: tGLM, Currency: "CNY", Mode: ModeUnified, Unified: rat("10"), EffectiveFrom: d1.AddDate(0, 0, 5), Enabled: true, Version: 2}
	prices := []Price{v2, v1}
	u := func(d time.Time) Usage { return Usage{Date: d, Target: tGLM, TotalTokens: 1_000_000} }
	cases := []struct {
		day  int
		want string
	}{{0, "8.00"}, {4, "8.00"}, {5, "10.00"}, {9, "10.00"}}
	for _, tc := range cases {
		if got := Money(Compute(m, prices, u(d1.AddDate(0, 0, tc.day))).Amount, 2); got != tc.want {
			t.Errorf("day %d: got %s want %s", tc.day, got, tc.want)
		}
	}
}

func TestSameDayHigherVersionWins(t *testing.T) {
	m := Meter{tGLM: true}
	a := Price{Target: tGLM, Currency: "CNY", Mode: ModeUnified, Unified: rat("8"), EffectiveFrom: d1, Enabled: true, Version: 1}
	b := Price{Target: tGLM, Currency: "CNY", Mode: ModeUnified, Unified: rat("9"), EffectiveFrom: d1, Enabled: true, Version: 2}
	if got := Money(Compute(m, []Price{b, a}, Usage{Date: d1, Target: tGLM, TotalTokens: 1_000_000}).Amount, 2); got != "9.00" {
		t.Fatalf("got %s", got)
	}
}

func TestDisabledLatestVersionIsUnpriced(t *testing.T) {
	m := Meter{tGLM: true}
	v1 := Price{Target: tGLM, Currency: "CNY", Mode: ModeUnified, Unified: rat("8"), EffectiveFrom: d1, Enabled: true, Version: 1}
	// A disabled version carries no currency, mode or price.
	v2 := Price{Target: tGLM, EffectiveFrom: d1.AddDate(0, 0, 3), Enabled: false, Version: 2}
	if c := Compute(m, []Price{v1, v2}, Usage{Date: d1.AddDate(0, 0, 4), Target: tGLM, TotalTokens: 1}); c.Status != StatusUnpriced {
		t.Fatalf("got %+v", c)
	}
}

// Same model on two endpoints, different prices.
func TestSameModelDifferentEndpoints(t *testing.T) {
	a := Target{"ws", "endpoint", "a", "m"}
	b := Target{"ws", "endpoint", "b", "m"}
	m := Meter{a: true, b: true}
	pa := Price{Target: a, Currency: "CNY", Mode: ModeUnified, Unified: rat("1"), EffectiveFrom: d1, Enabled: true}
	pb := Price{Target: b, Currency: "CNY", Mode: ModeUnified, Unified: rat("3"), EffectiveFrom: d1, Enabled: true}
	ca := Compute(m, []Price{pa, pb}, Usage{Date: d1, Target: a, TotalTokens: 1_000_000})
	cb := Compute(m, []Price{pa, pb}, Usage{Date: d1, Target: b, TotalTokens: 1_000_000})
	if Money(ca.Amount, 2) != "1.00" || Money(cb.Amount, 2) != "3.00" {
		t.Fatalf("got %v %v", ca.Amount, cb.Amount)
	}
}

func TestMissingCacheCountDegrades(t *testing.T) {
	m := Meter{tDeepSeek: true}
	u := Usage{Date: d1, Target: tDeepSeek, PromptTokens: 1_000_000, CompletionTokens: 500_000}
	c := Compute(m, []Price{deepseekPrice(d1, 1)}, u)
	// all input at 4: 4 + 6 = 10
	if !c.Degraded || Money(c.Amount, 2) != "10.00" {
		t.Fatalf("got %+v %v", c, c.Amount)
	}
	u.CacheReadTokens = i64(2_000_000) // more than prompt: inconsistent
	if c := Compute(m, []Price{deepseekPrice(d1, 1)}, u); !c.Degraded {
		t.Fatalf("inconsistent cache count should degrade")
	}
}

func TestSplitWithoutCachePriceIgnoresCacheCount(t *testing.T) {
	p := deepseekPrice(d1, 1)
	p.CacheRead = nil
	c := Compute(Meter{tDeepSeek: true}, []Price{p}, Usage{Date: d1, Target: tDeepSeek,
		PromptTokens: 1_000_000, CompletionTokens: 500_000, CacheReadTokens: i64(300_000)})
	if c.Degraded || Money(c.Amount, 2) != "10.00" {
		t.Fatalf("got %+v %v", c, c.Amount)
	}
}

func TestSummarizeByCurrencyAndCounts(t *testing.T) {
	usd := Price{Target: tGLM, Currency: "USD", Mode: ModeUnified, Unified: rat("1"), EffectiveFrom: d1, Enabled: true}
	cny := Price{Target: tDeepSeek, Currency: "CNY", Mode: ModeUnified, Unified: rat("2"), EffectiveFrom: d1, Enabled: true}
	m := Meter{tGLM: true, tDeepSeek: true, tQwen: true}
	us := []Usage{
		{Date: d1, Target: tGLM, TotalTokens: 1_000_000},
		{Date: d1, Target: tDeepSeek, TotalTokens: 1_000_000},
		{Date: d1, Target: tDeepSeek, TotalTokens: 500_000},
		{Date: d1, Target: tQwen, TotalTokens: 1},
	}
	var cs []Cost
	for _, u := range us {
		cs = append(cs, Compute(m, []Price{usd, cny}, u))
	}
	s := Summarize(cs)
	if Money(s.ByCurrency["USD"], 2) != "1.00" || Money(s.ByCurrency["CNY"], 2) != "3.00" || s.Unpriced != 1 {
		t.Fatalf("got %+v", s)
	}
}

func TestComputeParts(t *testing.T) {
	d := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	ds := Target{"ws", "endpoint", "ds", "deepseek"}
	prices := []Price{{Target: ds, Currency: "CNY", Mode: ModeSplit, Enabled: true, Input: rat("4"), Output: rat("12"), CacheRead: rat("1"), EffectiveFrom: d, Version: 1}}
	hit := int64(700_000)
	c := Compute(Meter{ds: true}, prices, Usage{Date: d, Target: ds, TotalTokens: 1_600_000, PromptTokens: 1_000_000, CompletionTokens: 600_000, CacheReadTokens: &hit})
	if c.Parts == nil || c.Price == nil {
		t.Fatal("parts and price expected")
	}
	if c.Parts.Input.Cmp(rat("1.2")) != 0 || c.Parts.CacheRead.Cmp(rat("0.7")) != 0 || c.Parts.Output.Cmp(rat("7.2")) != 0 || c.Amount.Cmp(rat("9.1")) != 0 {
		t.Fatalf("parts = %v %v %v amount %v", c.Parts.Input, c.Parts.CacheRead, c.Parts.Output, c.Amount)
	}
	if c.Parts.InputTokens != 300_000 || c.Parts.CacheTokens != 700_000 {
		t.Fatalf("tokens = %+v", c.Parts)
	}
	// degraded: all input at the input price
	c = Compute(Meter{ds: true}, prices, Usage{Date: d, Target: ds, TotalTokens: 1_000_000, PromptTokens: 1_000_000})
	if !c.Degraded || c.Parts.InputTokens != 1_000_000 || c.Parts.CacheTokens != 0 || c.Parts.Input.Cmp(rat("4")) != 0 {
		t.Fatalf("degraded = %+v", c.Parts)
	}
	// unified has no parts
	gl := Target{"ws", "endpoint", "g", "glm"}
	c = Compute(Meter{gl: true}, []Price{{Target: gl, Currency: "CNY", Mode: ModeUnified, Enabled: true, Unified: rat("8"), EffectiveFrom: d}}, Usage{Date: d, Target: gl, TotalTokens: 2_000_000})
	if c.Parts != nil || c.Amount.Cmp(rat("16")) != 0 {
		t.Fatal("unified must not split")
	}
}
