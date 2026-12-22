package storetest

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// testUsageMediaGeneration holds both backends to a media generation call's
// row (RFC IT): its pieces, tokens, seconds and cost read back as written; they
// survive the fold into the archive once, summed with the recent rows; the
// class is background; and a row whose units contradict its purpose is refused.
func testUsageMediaGeneration(t *testing.T, s store.Store) {
	ctx := context.Background()
	old := time.Now().Add(-10 * 24 * time.Hour)
	mk := func(purpose string, pieces int64, seconds, cost float64, ts time.Time) store.TokenUsageRow {
		return store.TokenUsageRow{RunID: "r_media", TenantID: "media", Provider: "p", Model: "m", CredentialSource: "operator",
			OutputTokens: 100, Cost: cost, CostCurrency: "USD", TS: ts, Purpose: purpose, Pieces: pieces, AudioSeconds: seconds}
	}
	rows := []store.TokenUsageRow{
		mk(store.UsagePurposeImageGeneration, 1, 0, 0.5, old),
		mk(store.UsagePurposeImageGeneration, 2, 0, 0.25, old),
		mk(store.UsagePurposeImageGeneration, 4, 0, 0.125, time.Now()),
		mk(store.UsagePurposeSoundGeneration, 1, 2.5, 0, time.Now()),
		mk(store.UsagePurposeMusicGeneration, 1, 30, 0, time.Now()),
	}
	for i, r := range rows {
		r.Iteration = i
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatalf("RecordCallUsage(%s): %v", r.Purpose, err)
		}
	}
	got, err := s.TokenUsageForRun(ctx, "r_media")
	if err != nil || len(got) != len(rows) {
		t.Fatalf("TokenUsageForRun = %d rows, %v; want %d", len(got), err, len(rows))
	}
	for i, r := range got {
		if w := rows[i]; r.Purpose != w.Purpose || r.Pieces != w.Pieces || r.AudioSeconds != w.AudioSeconds || r.Cost != w.Cost || r.OutputTokens != 100 {
			t.Errorf("row %d = %+v, want %+v", i, r, w)
		}
	}
	for pass := range 2 {
		if _, err := s.RollupAndPruneUsage(ctx, time.Now().Add(-5*24*time.Hour)); err != nil {
			t.Fatalf("RollupAndPruneUsage pass %d: %v", pass, err)
		}
	}
	rep, err := s.UsageReport(ctx, store.UsageQuery{TenantID: "media", GroupBy: []store.UsageDimension{store.UsageByPurpose, store.UsageByClass}})
	if err != nil {
		t.Fatalf("UsageReport: %v", err)
	}
	want := map[string]store.UsageAggregate{
		store.UsagePurposeImageGeneration: {Pieces: 7, Cost: 0.875, CallCount: 3},
		store.UsagePurposeSoundGeneration: {Pieces: 1, AudioSeconds: 2.5, CallCount: 1},
		store.UsagePurposeMusicGeneration: {Pieces: 1, AudioSeconds: 30, CallCount: 1},
	}
	if len(rep) != len(want) {
		t.Errorf("report = %+v, want one row per purpose", rep)
	}
	for _, a := range rep {
		w := want[a.Purpose]
		if a.Pieces != w.Pieces || a.CallCount != w.CallCount || a.AudioSeconds != w.AudioSeconds ||
			math.Abs(a.Cost-w.Cost) > 1e-9 || a.Class != store.UsageClassBackground {
			t.Errorf("%s = %+v, want %+v in background", a.Purpose, a, w)
		}
	}

	for name, r := range map[string]store.TokenUsageRow{
		"negative pieces":    mk(store.UsagePurposeImageGeneration, -1, 0, 0, old),
		"pieces on chat":     mk("", 1, 0, 0, old),
		"pieces on tts":      mk(store.UsagePurposeTTS, 1, 1, 0, old),
		"seconds on a photo": mk(store.UsagePurposeImageGeneration, 1, 1, 0, old),
	} {
		if err := s.RecordCallUsage(ctx, r); err == nil {
			t.Errorf("%s: RecordCallUsage succeeded, want refused", name)
		}
	}
}

func generationUsageTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"UsageMediaGeneration", testUsageMediaGeneration},
	}
}
