package otel_test

import (
	"context"
	"testing"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The GenAI semconv says gen_ai.usage.input_tokens SHOULD include the cache
// read and creation tokens; loomcycle's own buckets are disjoint (RFC IL), so
// the span's loomcycle.input_tokens stays the uncached remainder.
func TestModelCallSpan_GenAIInputTokensIncludeCachedTokens(t *testing.T) {
	exp := withInMemoryExporter(t)
	_, span := lcotel.RecordModelCall(context.Background(), lcotel.ModelCallAttrs{Provider: "deepseek", Model: "m"})
	lcotel.SetModelCallResult(span, lcotel.ModelCallResult{Usage: &lcotel.ModelUsage{
		InputTokens: 1361, CacheReadTokens: 18432, CacheWriteTokens: 100, OutputTokens: 7,
	}})
	span.End()

	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	want := map[string]attribute.Value{
		"gen_ai.usage.input_tokens": attribute.IntValue(19893),
		lcotel.AttrInputTokens:      attribute.IntValue(1361),
	}
	for _, kv := range spans[0].Attributes {
		if w, ok := want[string(kv.Key)]; ok {
			if kv.Value != w {
				t.Errorf("attr %q = %v, want %v", kv.Key, kv.Value.Emit(), w.Emit())
			}
			delete(want, string(kv.Key))
		}
	}
	for k := range want {
		t.Errorf("attr %q missing", k)
	}
}

// The gen_ai.client.token.usage input point is the whole prompt; the
// loomcycle.tokens input series stays the uncached bucket.
func TestGenAITokenUsage_InputIncludesCachedTokens(t *testing.T) {
	otlp := sdkmetric.NewManualReader()
	render := withMetrics(t, false, 0, otlp)
	lcotel.RecordUsage(context.Background(), lcotel.UsageRecord{
		Tenant: "t", Provider: "deepseek", Model: "m", Key: "operator",
		Input: 1361, CacheRead: 18432, CacheWrite: 100, Output: 7, Chat: true,
	})

	var rm metricdata.ResourceMetrics
	if err := otlp.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	var got int64 = -1
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "gen_ai.client.token.usage" {
				continue
			}
			h, ok := m.Data.(metricdata.Histogram[int64])
			if !ok {
				t.Fatalf("gen_ai.client.token.usage is %T", m.Data)
			}
			for _, dp := range h.DataPoints {
				if v, _ := dp.Attributes.Value("gen_ai.token.type"); v.AsString() == "input" {
					got = dp.Sum
				}
			}
		}
	}
	if got != 19893 {
		t.Errorf("gen_ai.client.token.usage input sum = %d, want 19893", got)
	}
	mustValue(t, render(lcotel.PromOptions{}), "loomcycle_tokens_total", map[string]string{"type": "input"}, 1361)
}
