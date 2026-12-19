package http

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestUsage_AppCallsSideCallsAreOriginApp — the embeddings, reranks and
// transcriptions a workspace program's tool call makes are charged to its
// run with origin app (RFC IO §5.1, Amendment 1 Q-B: recorded, not capped);
// the same calls made for the run's model carry no origin.
func TestUsage_AppCallsSideCallsAreOriginApp(t *testing.T) {
	srv, st := newUsageTestServer(t)
	run := tools.WithRunIdentity(tools.WithRunID(context.Background(), "run-origin"),
		tools.RunIdentityValue{TenantID: "t1", UserID: "u1", SessionID: "s1"})
	app := tools.WithAppCall(run, &tools.AppCall{Tool: "Document"})

	for _, ctx := range []context.Context{app, run} {
		srv.RecordEmbedCall(ctx, providers.EmbedCall{Provider: "openai", Model: "te3s", Texts: 1, Chars: 10, InputTokens: 3, TokensReported: true})
		srv.SideCallUsage(store.UsagePurposeRerank)(ctx, &providers.Usage{InputTokens: 7, Provider: "p", Model: "m"})
		if err := srv.RecordTranscriptionUsage(ctx, TranscriptionUsage{Purpose: store.UsagePurposeOCR, Provider: "p", Model: "ocr", InputTokens: 4}); err != nil {
			t.Fatalf("RecordTranscriptionUsage: %v", err)
		}
	}

	rows, err := st.TokenUsageForRun(context.Background(), "run-origin")
	if err != nil || len(rows) != 6 {
		t.Fatalf("rows = %d, %v; want 6", len(rows), err)
	}
	got := map[string]int{}
	for _, r := range rows {
		got[r.Purpose+"/"+r.Origin]++
	}
	want := map[string]int{
		"embedding/app": 1, "rerank/app": 1, "ocr/app": 1,
		"embedding/": 1, "rerank/": 1, "ocr/": 1,
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("rows by purpose/origin = %v, want %v", got, want)
			break
		}
	}
}
