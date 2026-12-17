package config

import "testing"

// TestPricing_CostBillsEachCacheBucketOnce: input, output, the 5-minute
// write, the long-TTL write and the cache read are disjoint buckets (RFC IL
// §3.1), each billed once at its own price.
func TestPricing_CostBillsEachCacheBucketOnce(t *testing.T) {
	p := PricingConfig{Models: map[string]ModelPrice{
		"anthropic/sonnet": {Input: 3, Output: 15, CacheWrite: 3.75, CacheWriteLong: 6, CacheRead: 0.3},
	}}
	// 1000*3 + 500*15 + (300-200)*3.75 + 200*6 + 4000*0.3
	// = 3000 + 7500 + 375 + 1200 + 1200 = 13275 / 1e6.
	cost, _, ok := p.Cost("anthropic", "sonnet", TokenCounts{Input: 1000, Output: 500, CacheWrite: 300, CacheWriteLong: 200, CacheRead: 4000})
	if !ok || !approx(cost, 0.013275) {
		t.Errorf("cost = (%v, %v), want 0.013275", cost, ok)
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

// TestPricing_CacheWriteLongReadFromYAML: the per-model long-TTL write
// price is the cache_write_long key.
func TestPricing_CacheWriteLongReadFromYAML(t *testing.T) {
	cfg, err := LoadLayers(Layer{Name: "op", Data: []byte(`
defaults: { provider: anthropic, model: x }
pricing:
  models:
    "anthropic/sonnet": { input: 3, output: 15, cache_write: 3.75, cache_write_long: 6, cache_read: 0.3 }
`)})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := cfg.Pricing.Models["anthropic/sonnet"].CacheWriteLong; got != 6 {
		t.Errorf("cache_write_long = %v, want 6", got)
	}
}
