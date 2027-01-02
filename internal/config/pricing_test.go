package config

import (
	"math"
	"reflect"
	"testing"
)

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// priceTable has a price of every unit, a currency of its own beside the
// table's default, and listed rows at zero.
var priceTable = PricingConfig{Currency: "USD", Models: map[string]ModelPrice{
	"anthropic/opus":  {Input: 15, Output: 75, CacheWrite: 18.75, CacheRead: 1.5}, // $ per 1M tokens
	"anthropic/long":  {Input: 3, Output: 15, CacheWrite: 3.75, CacheWriteLong: 6, CacheRead: 0.3},
	"openai/whisper":  {PerMinute: 0.006},
	"openai/tts":      {PerMillionChars: 15},
	"openai/all":      {Input: 2.5, PerMinute: 0.015, PerMillionChars: 12, Currency: "GBP"},
	"openai/embed":    {Input: 0.02},
	"gemini/embed":    {Input: 0.15, PerMillionChars: 0.04},
	"local/free":      {Currency: "EUR"},
	"local/perminute": {PerMinute: 0.5},
}}

// Each unit bills at its own price only: tokens per million, audio per minute,
// speech per million characters, an embedding by its tokens when the provider
// reported them and else by its characters. A pair that is not listed is
// unpriced (ok=false, no currency, a NULL cost), which is not the genuine zero
// of a listed free model. A model's own currency overrides the table's.
func TestPricing_EachUnitBillsAtItsOwnPrice(t *testing.T) {
	const unpriced = ""
	want := func(name string, cost float64, currency string) func(float64, string, bool) {
		return func(gotCost float64, gotCurrency string, ok bool) {
			t.Helper()
			if ok != (currency != unpriced) || gotCurrency != currency || !approx(gotCost, cost) {
				t.Errorf("%s = (%v, %q, %v), want (%v, %q)", name, gotCost, gotCurrency, ok, cost, currency)
			}
		}
	}
	// 1000*15 + 500*75 + 200*18.75 + 100*1.5 = 56400 / 1e6.
	want("tokens", 0.0564, "USD")(priceTable.Cost("anthropic", "opus", TokenCounts{Input: 1000, Output: 500, CacheWrite: 200, CacheRead: 100}))
	// Input, output, the 5-minute write, the long-TTL write and the cache read
	// are disjoint buckets (RFC IL §3.1), each billed once:
	// 1000*3 + 500*15 + (300-200)*3.75 + 200*6 + 4000*0.3 = 13275 / 1e6.
	want("tokens, each cache bucket once", 0.013275, "USD")(priceTable.Cost("anthropic", "long", TokenCounts{Input: 1000, Output: 500, CacheWrite: 300, CacheWriteLong: 200, CacheRead: 4000}))
	want("tokens of a model priced in every unit", 2.5, "GBP")(priceTable.Cost("openai", "all", TokenCounts{Input: 1_000_000}))
	want("tokens, a listed free model", 0, "EUR")(priceTable.Cost("local", "free", TokenCounts{Input: 999, Output: 999}))
	want("tokens, not listed", 0, unpriced)(priceTable.Cost("openai", "gpt-9", TokenCounts{Input: 100, Output: 100}))

	want("90 s of audio", 0.009, "USD")(priceTable.CostSeconds("openai", "whisper", 90))
	want("audio of a model priced in every unit", 0.015, "GBP")(priceTable.CostSeconds("openai", "all", 60))
	want("audio, a listed free model", 0, "EUR")(priceTable.CostSeconds("local", "free", 600))
	want("audio, not listed", 0, unpriced)(priceTable.CostSeconds("openai", "whisper-9", 60))

	want("4 380 characters", 0.0657, "USD")(priceTable.CostChars("openai", "tts", 4380))
	want("characters of a model priced in every unit", 12, "GBP")(priceTable.CostChars("openai", "all", 1_000_000))
	want("characters, a listed free model", 0, "EUR")(priceTable.CostChars("local", "free", 100000))
	want("characters, priced only per minute", 0, "USD")(priceTable.CostChars("local", "perminute", 100000))
	want("characters, not listed", 0, unpriced)(priceTable.CostChars("openai", "tts-9", 100))

	want("embedding by tokens", 0.02, "USD")(priceTable.CostEmbedding("openai", "embed", 1_000_000, true, 0))
	// Unpriced, not free: there is no count, and no price for what there is.
	want("embedding, no count, token price only", 0, unpriced)(priceTable.CostEmbedding("openai", "embed", 0, false, 5000))
	want("embedding, no count, by characters", 0.08, "USD")(priceTable.CostEmbedding("gemini", "embed", 0, false, 2_000_000))
	want("embedding, a listed free model", 0, "EUR")(priceTable.CostEmbedding("local", "free", 500, true, 2000))
	want("embedding, not listed", 0, unpriced)(priceTable.CostEmbedding("x", "y", 10, true, 10))

	var empty PricingConfig
	want("tokens, empty table", 0, unpriced)(empty.Cost("anthropic", "opus", TokenCounts{Input: 1}))
	want("audio, empty table", 0, unpriced)(empty.CostSeconds("openai", "whisper", 60))
	want("characters, empty table", 0, unpriced)(empty.CostChars("openai", "tts", 100))
}

// The cost paths share one lookup, so they agree on a pair's currency: the
// model's own, then the table's, then USD.
func TestPricing_CurrencyIsTheModelsThenTheTablesThenUSD(t *testing.T) {
	for _, c := range []struct {
		table PricingConfig
		want  string
	}{
		{PricingConfig{Models: map[string]ModelPrice{"a/b": {PerMillionChars: 1}}}, "USD"},
		{PricingConfig{Currency: "EUR", Models: map[string]ModelPrice{"a/b": {PerMillionChars: 1}}}, "EUR"},
		{PricingConfig{Currency: "EUR", Models: map[string]ModelPrice{"a/b": {PerMillionChars: 1, Currency: "JPY"}}}, "JPY"},
		{PricingConfig{Currency: "EUR"}, ""}, // not listed: unpriced
	} {
		_, tokens, _ := c.table.Cost("a", "b", TokenCounts{Input: 1})
		_, chars, _ := c.table.CostChars("a", "b", 1)
		_, seconds, _ := c.table.CostSeconds("a", "b", 1)
		if tokens != c.want || chars != c.want || seconds != c.want {
			t.Errorf("table %+v: Cost %q, CostChars %q, CostSeconds %q; want %q of each", c.table, tokens, chars, seconds, c.want)
		}
	}
}

// TestPricing_CostFallsBackForUnpricedCacheBuckets: a model listed with no
// cache prices bills a cache read and a cache write at its input price, and
// a long write at the 5-minute write price, rather than for free.
func TestPricing_CostFallsBackForUnpricedCacheBuckets(t *testing.T) {
	cases := []struct {
		name  string
		price ModelPrice
		want  float64
	}{
		// 100 read + 50 write (20 of it long) all at input 2: 150*2.
		{"no cache prices", ModelPrice{Input: 2}, 300},
		// read at input 2, writes at cache_write 4: 100*2 + 50*4.
		{"no read price", ModelPrice{Input: 2, CacheWrite: 4}, 400},
		// read 0.5, 30 short at 4, 20 long at the short price 4.
		{"no long-write price", ModelPrice{Input: 2, CacheWrite: 4, CacheRead: 0.5}, 250},
		// read 0.5, 30 short at input 2, 20 long at 8.
		{"long only", ModelPrice{Input: 2, CacheWriteLong: 8, CacheRead: 0.5}, 270},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := PricingConfig{Models: map[string]ModelPrice{"x/m": tc.price}}
			cost, _, _ := p.Cost("x", "m", TokenCounts{CacheRead: 100, CacheWrite: 50, CacheWriteLong: 20})
			if !approx(cost, tc.want/1e6) {
				t.Errorf("cost = %v, want %v", cost, tc.want/1e6)
			}
		})
	}
}

func TestPricing_EveryUnitIsReadFromYAML(t *testing.T) {
	got := mustLoadYAML(t, yamlDefaults+`
pricing:
  models:
    "a/b": { input: 3, output: 15, cache_write: 3.75, cache_write_long: 6, cache_read: 0.3, per_minute: 0.006, per_million_chars: 15, currency: EUR }
`).Pricing.Models["a/b"]
	want := ModelPrice{Input: 3, Output: 15, CacheWrite: 3.75, CacheWriteLong: 6, CacheRead: 0.3, PerMinute: 0.006, PerMillionChars: 15, Currency: "EUR"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("price = %+v, want %+v", got, want)
	}
}
