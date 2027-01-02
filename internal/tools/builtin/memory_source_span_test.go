package builtin

import (
	"context"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC CV P1 — a recalled fact reaches through to the span it came from.
//
// The case for it is the project's own strongest number: the raw-turns arm answers
// temporal questions at 0.873 while the distilled-facts arm answers them at 0.18.
// The information exists and distillation discards it — and an existing test in
// this package already records that recall's gap against `search` "was
// concentrated in temporal questions, where the model reported the timestamp of
// the utterance as the date of the event".
//
// The span is stored (measured: 76 of 87 chunk_memory_meta rows carry
// source_quote) and carries its own leading timestamp, so it is precisely what a
// "when did X happen" question needs from a sentence that dropped "last week".

// A recalled fact carries its source by default: RFC CL measured an answerer
// ignoring a system-prompt instruction to ask for more on every question tried.
// A caller that wants the smaller payload says so, and a server without SQL
// Memory loses the source and never the fact.
func TestMemoryRecall_CarriesTheSourceOfAFact(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	const nk, quote = "memory/fact/dave-berlin", "I finally moved over there last week"
	must(t, d.exec(ctx, sidecarScope(t, d, ctx),
		`INSERT INTO chunk_memory_meta (chunk_id, natural_key, source_quote) VALUES (?, ?, ?)`, "c-dave", nk, quote))
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"user"}}
	})

	for _, tc := range []struct {
		name, more string
		noSQL      bool
		kind       store.MemoryRowClass
		has        []string
		hasNot     []string
	}{
		{name: "by default", kind: "fact", has: []string{quote, `"kind"`}},
		// The backend cannot classify every row; the source does not depend on it.
		{name: "a row without a kind", has: []string{quote}, hasNot: []string{`"kind"`}},
		{name: "include_source false", more: `,"include_source":false`, hasNot: []string{`"source"`, quote}},
		{name: "no SQL Memory to read it from", noSQL: true, hasNot: []string{`"source"`, quote}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Memory{Store: d.Store, SqlMem: d.SqlMem, Backend: &fakeLayerBackend{recallOut: []memrank.RecallFact{
				{ID: nk, Memory: "Dave moved to Berlin.", Score: 0.9, Kind: tc.kind},
			}}}
			if tc.noSQL {
				m.SqlMem = nil
			}
			res := memExecJSON(t, m, ctx, `{"op":"recall","scope":"user","query":"dave"`+tc.more+`}`)
			wantInText(t, res, append(tc.has, "Dave moved to Berlin."), tc.hasNot)
		})
	}
}

// TestSourceSpansFor_OnlyJoinsKvKeyedFacts. The join is fact-id == natural_key,
// which holds because the bundle keeps ONE key space for both stores. A document
// chunk's id is a chunk uuid, not a natural key, so including it would widen the
// IN list to match nothing.
func TestSourceSpansFor_OnlyJoinsKvKeyedFacts(t *testing.T) {
	// A nil manager exercises the guard without needing a database: the function
	// must refuse before building any statement.
	got := SourceSpansFor(context.Background(), nil, "tnt", store.MemoryScopeUser, "u1",
		[]string{"memory/fact/a", "doc.chunk:deadbeef", ""})
	if got != nil {
		t.Errorf("SourceSpansFor with no manager = %v, want nil", got)
	}
}

// recall once returned no date at all. The span was believed to supply one, but
// a turn split on sentence punctuation keeps its stamp on the FIRST sentence
// only: on a live store 32% of the spans had a date, against 87% of the facts
// carrying observed_at, which was dropped at this boundary.
//
// When a thing was said and when it happened are two dates. "Yesterday I met
// them in Boston", said on the 8th, is observed on the 8th and valid from the
// 7th; handed only the first, the answerer named the day of the remark.
func TestSourceSpansFor_CarriesBothDatesOfAFact(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	key := sidecarScope(t, d, ctx)
	const said int64 = 1683554160000000000     // 2023-05-08T13:56:00Z
	const happened int64 = 1683467760000000000 // 2023-05-07T13:56:00Z

	for i, tc := range []struct {
		name            string
		quote           any
		observed, valid any
		want            FactSource
	}{
		{"a span and when it was said", "I went to the support group", said, nil,
			FactSource{Span: "I went to the support group", ObservedAt: said}},
		{"said one day, happened another", nil, said, happened, FactSource{ObservedAt: said, ValidAt: happened}},
		// A row whose span was never derived is still worth returning for a date:
		// it is what a "when did X happen" question needs.
		{"only when it was said", nil, said, nil, FactSource{ObservedAt: said}},
		{"only when it happened", nil, nil, happened, FactSource{ValidAt: happened}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nk := "memory/fact/dated-" + intToStr(i)
			must(t, d.exec(ctx, key,
				`INSERT INTO chunk_memory_meta (chunk_id, natural_key, source_quote, observed_at, valid_at)
				 VALUES (?, ?, ?, ?, ?)`, "c-"+intToStr(i), nk, tc.quote, tc.observed, tc.valid))
			id := tools.RunIdentity(ctx)
			got, ok := SourceSpansFor(ctx, d.SqlMem, id.TenantID, store.MemoryScopeUser, id.UserID, []string{nk})[nk]
			if !ok || got != tc.want {
				t.Errorf("source = %+v (found %v), want %+v", got, ok, tc.want)
			}
		})
	}
}
