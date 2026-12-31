package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// absentScopeArgs gives a read op the arguments it needs to get past its own
// validation. An op with no entry is sent bare.
var absentScopeArgs = map[string]string{
	"get_document":      `"id":"ffffffffffffffffffffffffffffffff"`,
	"get_release":       `"id":"ffffffffffffffffffffffffffffffff"`,
	"release_snapshot":  `"id":"ffffffffffffffffffffffffffffffff"`,
	"release_diff":      `"from_release":"ffffffffffffffffffffffffffffffff","to_release":"current"`,
	"get_binding":       `"document_id":"ffffffffffffffffffffffffffffffff"`,
	"documents_summary": `"under_path":"/"`,
	"get_chunk":         `"id":"ffffffffffffffffffffffffffffffff"`,
	"lineage":           `"id":"ffffffffffffffffffffffffffffffff"`,
	"graph_recall":      `"query":"anything"`,
	"verbatim_answer":   `"query":"anything"`,
	"get_edges":         `"document_id":"ffffffffffffffffffffffffffffffff"`,
	"get_edge":          `"id":"ffffffffffffffffffffffffffffffff"`,
	"effective_policy":  `"id":"ffffffffffffffffffffffffffffffff"`,
	"memberships":       `"id":"ffffffffffffffffffffffffffffffff"`,
	"place":             `"document_ids":["ffffffffffffffffffffffffffffffff"]`,
	"extract_citations": `"document_id":"ffffffffffffffffffffffffffffffff"`,
	"get_asset":         `"id":"ffffffffffffffffffffffffffffffff"`,
	"export_md":         `"id":"ffffffffffffffffffffffffffffffff"`,
	"export_canvas":     `"id":"ffffffffffffffffffffffffffffffff"`,
	"history":           `"id":"ffffffffffffffffffffffffffffffff"`,
	"get_annotation":    `"id":"ffffffffffffffffffffffffffffffff"`,
	"annotation_inputs": `"id":"ffffffffffffffffffffffffffffffff"`,
	"get_version":       `"id":"ffffffffffffffffffffffffffffffff","revision":1`,
	"diff":              `"id":"ffffffffffffffffffffffffffffffff","from_revision":1,"to_revision":2`,
	"backlinks":         `"id":"ffffffffffffffffffffffffffffffff"`,
	"search":            `"query":"anything"`,
	"related":           `"id":"ffffffffffffffffffffffffffffffff"`,
	"unlinked_mentions": `"id":"ffffffffffffffffffffffffffffffff"`,
	"diff_remote":       `"id":"ffffffffffffffffffffffffffffffff"`,
	"classify":          `"document_id":"ffffffffffffffffffffffffffffffff","write":"report"`,
	"resolve_anchor":    `"work_key":"law:none"`,
	"find_duplicates":   `"under_path":"/"`,
	"measure":           `"measure":"count"`,
}

// absentScopeCalls are further shapes of a read, beyond one call per op.
var absentScopeCalls = []string{
	`{"op":"query_chunks","type":"fact","under_path":"/"}`,
	`{"op":"get_document","path":"/memory/user_root"}`,
	`{"op":"export_md","path":"/memory/user_root"}`, // the template, in the user scope
	`{"op":"describe_ontology","with_counts":true,"with_stats":true}`,
	`{"op":"list_statements","summarize":true}`,
	`{"op":"query_documents","title_contains":"x"}`,
	`{"op":"graph_snapshot","include":["documents","chunks","edges","dirents","facts"]}`,
	`{"op":"find_duplicates","under_path":"/","propose":false}`,
}

// Reading a scope that was never written answers exactly what a scope with no
// documents answers, and leaves it uncreated.
func testReadsCreateNoScope(t *testing.T, d *Document, base context.Context) {
	base = tools.UpdateRunPolicy(base, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"agent", "user", "tenant"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"agent", "user", "tenant"}}
	})
	run := func(subject string) context.Context {
		return tools.WithRunIdentity(base, tools.RunIdentityValue{UserID: subject, TenantID: "tnt-" + subject})
	}
	absent, empty := run("absent"), run("empty")
	for _, scope := range []string{"user", "tenant"} {
		key, _, err := d.resolveScope(empty, scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.ensureSchema(empty, key); err != nil {
			t.Fatal(err)
		}
	}
	var calls []string
	for op := range documentReadOnlyOps {
		args := absentScopeArgs[op]
		if args != "" {
			args = "," + args
		}
		calls = append(calls, `{"op":"`+op+`"`+args+`}`)
	}
	calls = append(calls, absentScopeCalls...)
	existed := map[string]bool{}
	for _, call := range calls {
		for _, scope := range []string{"user", "tenant"} {
			var m map[string]any
			if err := json.Unmarshal([]byte(call), &m); err != nil {
				t.Fatalf("%s: %v", call, err)
			}
			m["scope"] = scope
			raw, _ := json.Marshal(m)
			want, werr := d.Execute(empty, raw)
			got, gerr := d.Execute(absent, raw)
			if (werr == nil) != (gerr == nil) || want.IsError != got.IsError || maskTimes(want.Text) != maskTimes(got.Text) {
				t.Errorf("%s\n on an empty scope: error=%v %v %s\n on an absent one: error=%v %v %s", raw, want.IsError, werr, want.Text, got.IsError, gerr, got.Text)
			}
			for _, sc := range []string{"user", "tenant"} {
				key, _, _ := d.resolveScope(absent, sc)
				there, err := d.SqlMem.ScopeExists(absent, key)
				if err != nil {
					t.Fatal(err)
				}
				if there && !existed[sc] {
					existed[sc] = true
					t.Errorf("%s created the %s scope", raw, sc)
				}
			}
		}
	}
	assertStandInEmpty(t, d, absent)
}

// assertStandInEmpty fails if any document table every tenant's reads share holds
// a row.
func assertStandInEmpty(t *testing.T, d *Document, ctx context.Context) {
	t.Helper()
	key, _, _ := d.resolveScope(tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "nobody", TenantID: "nowhere"}), "user")
	standIn, absent, err := d.docSQL().StandIn(readsCreateNothing(ctx), key)
	if err != nil || !absent {
		t.Fatalf("StandIn = %v, %v", absent, err)
	}
	for _, table := range documentTableNames {
		res, err := d.docSQL().Query(ctx, standIn, `SELECT count(*) FROM `+table, nil)
		if schemaMissing(err) {
			continue // a migration's scratch table
		}
		if err != nil {
			t.Fatal(err)
		}
		if n := asInt(res.Rows[0][0]); n != 0 {
			t.Errorf("the shared stand-in holds %d rows in %s", n, table)
		}
	}
}

// scopes_counted: ontology_signals says how many scopes it looked at.
var absentScopeVolatile = regexp.MustCompile(`"([a-z_]*_at|as_of|generated|now|scopes_counted)":[0-9]+`)

func maskTimes(s string) string { return absentScopeVolatile.ReplaceAllString(s, `"$1":0`) }

func TestDocumentAbsentScope_ReadsCreateNothing(t *testing.T) {
	t.Run("in a run", func(t *testing.T) {
		d, ctx, _ := documentFixture(t)
		testReadsCreateNoScope(t, d, ctx)
	})
	t.Run("operator with vectors", func(t *testing.T) {
		d, ctx := relatedFixture(t)
		testReadsCreateNoScope(t, d, tools.WithCallerTier(ctx, tools.TierOperatorPlane))
	})
}

func TestDocumentAbsentScope_ReadsCreateNothing_Postgres(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	testReadsCreateNoScope(t, d, tools.WithCallerTier(ctx, tools.TierOperatorPlane))
	res, err := d.docSQL().ListScopes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range res {
		if k.Tenant != "tnt-empty" {
			t.Errorf("scope %+v is listed", k)
		}
	}
}

// The Go reads that do not go through an op create nothing either.
func TestDocumentAbsentScope_GoReadsCreateNothing(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "absent", TenantID: "tnt"})
	key, _, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	offRun := tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	for name, read := range map[string]func() error{
		"boardChunk":  func() error { _, _, err := d.boardChunk(ctx, "user", "none"); return err },
		"ReadAsset":   func() error { _, _, _, err := d.ReadAsset(ctx, "user", "none"); return err },
		"Undescribed": func() error { _, err := d.ListUndescribedAssets(ctx, "user", 10); return err },
		"FactChunks": func() error {
			_, err := d.FactChunksByNaturalKey(ctx, "tnt", "user", "absent")
			return err
		},
		"TablesAbsent": func() error {
			absent, err := d.documentTablesAbsent(ctx, key)
			if err == nil && !absent {
				t.Error("documentTablesAbsent = false for a scope that does not exist")
			}
			return err
		},
		"PathDocuments": func() error {
			set, ok := d.PathDocuments(ctx, "user")
			if !ok {
				return errors.New("the document plane did not answer")
			}
			if _, err := set.Readable(ctx, []string{"none"}); err != nil {
				return err
			}
			set.ExpandType(ctx, "note")
			_, err := set.Facts(ctx, []string{"none"})
			return err
		},
		"SourceSpans": func() error {
			SourceSpansFor(ctx, d.SqlMem, "tnt", store.MemoryScopeUser, "absent", []string{"memory/fact/1"})
			return nil
		},
		"DeriveUnits dry run": func() error {
			_, err := d.DeriveUnits(ctx, "user", nil, DeriveUnitsOptions{DryRun: true})
			return err
		},
		"FeedView": func() error {
			v, err := d.OpenDocumentFeedView(ctx, "user")
			if err == nil {
				_, err = v.Frames(ctx, []store.MemoryChange{{Type: store.DocumentChangeUpdated, TenantID: "tnt", Scope: store.MemoryScopeUser, ScopeID: "absent", DocumentID: "none"}})
			}
			return err
		},
		"ListRulings": func() error {
			_, err := d.ListRulings(offRun, "user", connector.ListRulingsRequest{}, RuleAsOperator)
			return err
		},
		"JudgeAgreement": func() error { _, err := d.JudgeAgreement(offRun, "user"); return err },
		"Sections": func() error {
			if _, err := d.Sections(ctx, "user", "/none"); err == nil {
				t.Error("Sections of a missing path answered")
			}
			return nil
		},
	} {
		if err := read(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if there, _ := d.SqlMem.ScopeExists(ctx, key); there {
			t.Fatalf("%s created the scope", name)
		}
	}
}

// A write creates the scope, also after a read of it, and the read then sees it.
func TestDocumentAbsentScope_TheFirstWriteCreatesTheScope(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	testFirstWriteCreates(t, d, ctx)
}

func TestDocumentAbsentScope_TheFirstWriteCreatesTheScope_Postgres(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	testFirstWriteCreates(t, d, ctx)
}

func testFirstWriteCreates(t *testing.T, d *Document, ctx context.Context) {
	count := func() int {
		t.Helper()
		out, r := docExec(t, d, ctx, `{"op":"query_documents","scope":"user"}`)
		if r.IsError {
			t.Fatal(r.Text)
		}
		docs, _ := out["documents"].([]any)
		return len(docs)
	}
	if n := count(); n != 0 {
		t.Fatalf("%d documents before the first write", n)
	}
	if _, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"First"}`); r.IsError {
		t.Fatal(r.Text)
	}
	if n := count(); n != 1 {
		t.Errorf("%d documents after the first write, want 1", n)
	}
	// Dropped by another process or by the sweeper, it reads as empty again.
	key, _, _ := d.resolveScope(ctx, "user")
	if _, err := d.SqlMem.DropScope(ctx, key); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Errorf("%d documents after the drop, want 0", n)
	}
	if there, _ := d.SqlMem.ScopeExists(ctx, key); there {
		t.Error("a read created the dropped scope again")
	}
	assertStandInEmpty(t, d, ctx)
}

// A write reached inside a read's context of a scope that does not exist is
// refused, never made in the stand-in every tenant shares.
func TestDocumentAbsentScope_AWriteInsideAReadIsRefused(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	key, _, _ := d.resolveScope(ctx, "user")
	rctx := readsCreateNothing(ctx)
	if err := d.ensureSchema(rctx, key); err != nil {
		t.Fatal(err)
	}
	if err := d.exec(rctx, key, `DELETE FROM chunks`); !errors.Is(err, sqlmem.ErrPlaneAbsent) {
		t.Errorf("exec = %v, want ErrPlaneAbsent", err)
	}
	if err := d.withSqlTxn(rctx, key, func(string) error { return nil }); !errors.Is(err, sqlmem.ErrPlaneAbsent) {
		t.Errorf("withSqlTxn = %v, want ErrPlaneAbsent", err)
	}
	assertStandInEmpty(t, d, ctx)
}

// A caller's own SQL never runs in the stand-in, whose login role every tenant's
// reads share: it runs in the caller's scope.
func TestDocumentAbsentScope_RawSQLRunsInTheCallersOwnScope(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	testRawSQLScope(t, d, ctx)
}

func TestDocumentAbsentScope_RawSQLRunsInTheCallersOwnScope_Postgres(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	testRawSQLScope(t, d, ctx)
	out, r := docExec(t, d, ctx, `{"op":"query_chunks","scope":"user","sql":"SELECT current_schema() AS s"}`)
	if r.IsError {
		t.Fatal(r.Text)
	}
	key, _, _ := d.resolveScope(ctx, "user")
	own, err := d.docSQL().Query(ctx, key, `SELECT current_schema()`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := out["rows"].([]any)[0].([]any)[0]; got != own.Rows[0][0] {
		t.Errorf("raw sql ran in schema %v, the scope's own is %v", got, own.Rows[0][0])
	}
}

func testRawSQLScope(t *testing.T, d *Document, ctx context.Context) {
	t.Helper()
	if _, r := docExec(t, d, ctx, `{"op":"query_chunks","scope":"user","sql":"SELECT id FROM chunks"}`); r.IsError {
		t.Fatal(r.Text)
	}
	key, _, _ := d.resolveScope(ctx, "user")
	if there, err := d.SqlMem.ScopeExists(ctx, key); err != nil || !there {
		t.Errorf("raw sql of an absent scope ran somewhere else: exists = %v, %v", there, err)
	}
}
