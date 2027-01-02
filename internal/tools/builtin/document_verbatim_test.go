package builtin

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// verbatimFixture builds a Document with a working vector search (the same in-memory
// store + fake embedder the `related` tests use) and one document to hang facts on.
func verbatimFixture(t *testing.T) (*Document, context.Context, string, string) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	vs := newVectorStore(s)
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	emb := newFakeEmbedder("fake", "fake-embed-001",
		"github", "username", "denn", "postgres", "role", "createrole", "berlin", "lives")
	d := &Document{Store: vs, SqlMem: mgr, Bus: channels.NewBus(), Embedder: emb}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "verbatim-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a", UserID: "u1"})

	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Facts","path":"/v/one"}`)
	if r.IsError {
		t.Fatalf("create_document: %s", r.Text)
	}
	return d, ctx, out["document_id"].(string), out["root_chunk_id"].(string)
}

// mkFact writes a fact and optionally judges it, returning the chunk id.
func mkFact(t *testing.T, d *Document, ctx context.Context, doc, root, nk, body, quote, verdict string) string {
	t.Helper()
	req := fmt.Sprintf(`{"op":"upsert_chunk","scope":"user","document_id":%q,"parent_id":%q,`+
		`"natural_key":%q,"title":%q,"body":%q`, doc, root, nk, body, body)
	if quote != "" {
		req += fmt.Sprintf(`,"source_quote":%q`, quote)
	}
	out, r := docExec(t, d, ctx, req+`}`)
	if r.IsError {
		t.Fatalf("upsert %s: %s", nk, r.Text)
	}
	id := out["id"].(string)
	if verdict != "" {
		if _, jr := docExec(t, d, ctx, fmt.Sprintf(
			`{"op":"judge_fact","scope":"user","id":%q,"verdict":%q,"reason":"scripted"}`, id, verdict)); jr.IsError {
			t.Fatalf("judge %s: %s", nk, jr.Text)
		}
	}
	return id
}

// pgVerbatimFixture is verbatimFixture on the postgres SQL-Memory tier. No embedder and
// no vector store: the ops that need those are exercised on sqlite, and what this tier is
// here to prove is the COUNTING query.
func pgVerbatimFixture(t *testing.T) (*Document, context.Context, string, string) {
	t.Helper()
	dsn := os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN")
	if dsn == "" {
		t.Skip("set LOOMCYCLE_TEST_SQLMEM_PG_DSN to run the verification-stats postgres-tier test")
	}
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	dropAllSqlmemScopes(t, raw)
	mgr, err := sqlmem.NewPostgres(context.Background(), sqlmem.Config{
		PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 1000,
	})
	if err != nil {
		t.Fatalf("NewPostgres: %v", err)
	}
	t.Cleanup(func() {
		_ = mgr.Close()
		dropAllSqlmemScopes(t, raw)
		_ = raw.Close()
	})
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	d := &Document{Store: st, SqlMem: mgr, Bus: channels.NewBus()}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "pg-verbatim")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "u1", TenantID: "tnt"})
	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"PG facts"}`)
	if r.IsError {
		t.Fatalf("create_document(pg): %s", r.Text)
	}
	return d, ctx, asStr(out["document_id"]), asStr(out["root_chunk_id"])
}

// A lookup question is answered with a stored claim and the span it was checked
// against, word for word, or not at all. An unverified claim quoted verbatim
// reads as authority it has not earned: worse than a generated sentence, which
// invites the doubt a quotation suppresses. Each refusal says which rule held it
// back, because each leads to another next step.
func TestVerbatim_QuotesOnlyAClearVerifiedFact(t *testing.T) {
	const claim, span = "The user's github username is denn.", "my github username is denn"
	type fact struct{ body, quote, verdict string }
	for _, tc := range []struct {
		rule   string
		facts  []fact
		prose  string // a document chunk beside them
		query  string
		reason string   // "" = the claim is quoted
		also   []string // further keys a refusal gives
	}{
		{rule: "a verified fact is quoted with its span", facts: []fact{{claim, span, "supported"}}, query: "github username"},
		// Nobody asserted prose and it has no span, so it is no answer. It must
		// not out-rank one either: every store has documents beside its facts.
		{rule: "document prose neither answers nor blocks", facts: []fact{{claim, span, "supported"}},
			prose: "Notes about the github username convention we use.", query: "github username"},

		{rule: "an empty store", query: "github username", reason: "no stored fact"},
		{rule: "a fact nobody judged", facts: []fact{{claim, span, ""}}, query: "github username", reason: "has not been verified", also: []string{"chunk_id"}},
		// It is withheld from the fact surfaces so that it stops being asserted.
		{rule: "a fact the judge threw out", facts: []fact{{claim, span, "unsupported"}}, query: "github username", reason: "not affirmed outright"},
		// They are a question about which one is meant. The same words, so the
		// fake embedder scores them the same.
		{rule: "two facts that match equally", facts: []fact{{claim, span, "supported"}, {claim, "it is denn on github", "supported"}},
			query: "github username", reason: "about equally well", also: []string{"runner_up"}},
		// To answer with the worse match would be verified, and wrong.
		{rule: "a better match that is not verified", facts: []fact{{claim, span, ""}, {"The user's postgres role needs createrole.", "the role needs createrole", "supported"}},
			query: "github username", reason: "has not been verified", also: []string{"chunk_id"}},
		// The score and the floor tell a wrong threshold from a store that
		// holds nothing relevant.
		{rule: "a weak match", facts: []fact{{"The user's postgres role needs createrole.", "the role needs createrole", "supported"}},
			query: "berlin lives", reason: "not close enough", also: []string{"score", "min_score"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			d, ctx, doc, root := verbatimFixture(t)
			if tc.prose != "" {
				mustDef(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"parent_id":%q,"title":"Notes","body":%q}`, doc, root, tc.prose))
			}
			var first string
			for i, f := range tc.facts {
				id := mkFact(t, d, ctx, doc, root, fmt.Sprintf("fact:%d", i), f.body, f.quote, f.verdict)
				if i == 0 {
					first = id
				}
			}
			out := mustDef(t, d, ctx, `{"op":"verbatim_answer","scope":"user","query":"`+tc.query+`"}`)
			if tc.reason == "" {
				// A fact written outside a run is the operator's.
				for key, want := range map[string]any{"answered": true, "answer": claim, "source": span, "chunk_id": first, "origin": "operator"} {
					if out[key] != want {
						t.Errorf("%s = %v, want %v", key, out[key], want)
					}
				}
				return
			}
			if reason, _ := out["reason"].(string); out["answered"] != false || !strings.Contains(reason, tc.reason) {
				t.Errorf("answered = %v, reason %q; want no answer because %q", out["answered"], reason, tc.reason)
			}
			if _, has := out["answer"]; has {
				t.Errorf("a refusal carries the answer %v", out["answer"])
			}
			for _, key := range tc.also {
				if v, has := out[key]; !has || v == "" {
					t.Errorf("the refusal has no %s: %v", key, out)
				}
			}
		})
	}
}

// verificationTiers are the two SQL Memory tiers verification_stats counts on.
// sum(CASE WHEN …) is of another type on Postgres, its float literals compare by
// Postgres's own rules, and the exclusion of identity nodes is a correlated NOT
// EXISTS: each goes wrong as a plausible number, not as an error, and a
// decision is made on that number.
var verificationTiers = []struct {
	name    string
	fixture func(*testing.T) (*Document, context.Context, string, string)
}{{"sqlite", verbatimFixture}, {"postgres", pgVerbatimFixture}}

// wantStats checks the numbers of verification_stats.
func wantStats(t *testing.T, d *Document, ctx context.Context, want map[string]float64) {
	t.Helper()
	out := mustDef(t, d, ctx, `{"op":"verification_stats","scope":"user"}`)
	for field, n := range want {
		if out[field] != n {
			t.Errorf("%s = %v, want %v (full report: %v)", field, out[field], n, out)
		}
	}
}

// The populations are counted apart because they mean different things: a fact
// with no span can never be verified, one awaiting a judge can.
func TestVerificationStats_ReportsTheGateNumber(t *testing.T) {
	for _, tier := range verificationTiers {
		t.Run(tier.name, func(t *testing.T) {
			d, ctx, doc, root := tier.fixture(t)
			mkFact(t, d, ctx, doc, root, "f:1", "Claim one.", "quote one", "supported")
			mkFact(t, d, ctx, doc, root, "f:2", "Claim two.", "quote two", "unsupported")
			mkFact(t, d, ctx, doc, root, "f:3", "Claim three.", "quote three", "")
			mkFact(t, d, ctx, doc, root, "f:4", "Claim four.", "", "")
			wantStats(t, d, ctx, map[string]float64{
				"facts": 4, "with_span": 3, "judged": 2, "supported": 1, "withheld": 1,
				"unverifiable_no_span": 1, "awaiting_judge": 1, "verified_share": 0.25,
			})
		})
	}
}

// sum() over no rows is NULL on both tiers, so a fresh deployment is where a
// counting query returns a shape nobody expected.
func TestVerificationStats_EmptyStoreReportsZerosNotNulls(t *testing.T) {
	d, ctx, _, _ := verbatimFixture(t)
	out := mustDef(t, d, ctx, `{"op":"verification_stats","scope":"user"}`)
	if out["facts"] != float64(0) {
		t.Errorf("facts = %v, want 0", out["facts"])
	}
	for _, field := range []string{"with_span", "judged", "supported", "withheld"} {
		if v, ok := out[field]; ok && v != float64(0) {
			t.Errorf("%s = %v on an empty store, want 0 or absent", field, v)
		}
	}
	// A share of 0.00 would read as "nothing is verified", which is another
	// claim than "there is nothing to verify".
	if share, has := out["verified_share"]; has {
		t.Errorf("an empty store reported a verified_share of %v", share)
	}
}

// mkIdentityNode writes an entity IDENTITY node — the subject a fact is about — and
// links a fact to it with the `about` edge the consolidation pass uses. It carries no
// span, because a subject is a name and there is nothing in it for a quote to support.
func mkIdentityNode(t *testing.T, d *Document, ctx context.Context, doc, root, factID, nk, title string) string {
	t.Helper()
	out, r := docExec(t, d, ctx, fmt.Sprintf(
		`{"op":"upsert_chunk","scope":"user","document_id":%q,"parent_id":%q,`+
			`"natural_key":%q,"title":%q,"type":"object","subject":%q}`, doc, root, nk, title, title))
	if r.IsError {
		t.Fatalf("upsert identity %s: %s", nk, r.Text)
	}
	id := out["id"].(string)
	if _, lr := docExec(t, d, ctx, fmt.Sprintf(
		`{"op":"link_chunks","scope":"user","from_id":%q,"to_id":%q,"kind":"about"}`,
		factID, id)); lr.IsError {
		t.Fatalf("link about %s: %s", nk, lr.Text)
	}
	return id
}

// The consolidation pass writes an identity node beside each fact, and both
// carry entity metadata. An identity node can never carry a span, so counting
// it lowered the share with every new subject: measured on a live store, 0.579
// was reported where 0.846 was true, and 7 facts were called impossible to
// verify where the answer was 1.
func TestVerificationStats_IgnoresEntityIdentityNodes(t *testing.T) {
	for _, tier := range verificationTiers {
		t.Run(tier.name, func(t *testing.T) {
			d, ctx, doc, root := tier.fixture(t)
			f1 := mkFact(t, d, ctx, doc, root, "memory/fact/1", "Claim one.", "quote one", "supported")
			f2 := mkFact(t, d, ctx, doc, root, "memory/fact/2", "Claim two.", "quote two", "")
			mkIdentityNode(t, d, ctx, doc, root, f1, "object:thing-one", "thing one")
			mkIdentityNode(t, d, ctx, doc, root, f2, "object:thing-two", "thing two")
			wantStats(t, d, ctx, map[string]float64{
				"facts": 2, "with_span": 2, "judged": 1, "supported": 1,
				"unverifiable_no_span": 0, "awaiting_judge": 1, "verified_share": 0.5,
			})
		})
	}
}

// TestVerificationStats_CountsAFactWhoseChunkTypeIsNotFact.
//
// The trap that makes the obvious fix wrong, pinned as a test. A distilled fact's chunk
// type is the constant "fact", so `type = 'fact'` reads like the natural way to exclude
// identity nodes — but `remember` stamps the CALLER's type, and one operator-remembered
// fact on a live store landed as type `object` while carrying a span. Filtering on the
// type would have dropped a verified fact out of the coverage figure, which is the error
// direction that loses data rather than the one that merely dilutes.
func TestVerificationStats_CountsAFactWhoseChunkTypeIsNotFact(t *testing.T) {
	d, ctx, doc, root := verbatimFixture(t)
	// A remembered fact: typed by its caller, cites itself, and nothing is `about` it.
	mustDef(t, d, withStatementGrant(ctx, statementRememberGrant), fmt.Sprintf(
		`{"op":"upsert_chunk","scope":"user","document_id":%q,"parent_id":%q,`+
			`"natural_key":"memory/operator/remembered","title":"Remembered.","body":"Remembered.",`+
			`"source_quote":"Remembered.","type":"object","class":"evidential"}`, doc, root))
	wantStats(t, d, ctx, map[string]float64{"facts": 1, "with_span": 1})
}

// TestListFacts_ClaimsOnlyIsOptInAndTheDefaultStaysWIDE.
//
// Both directions in one test on purpose. list_facts' contract is "chunks that carry
// entity metadata", and the document-federation reconcile depends on that breadth — it
// syncs identity nodes too — so narrowing the DEFAULT would silently stop federating
// them. The opt-in is for the surfaces that read facts to a person or count coverage.
func TestListFacts_ClaimsOnlyIsOptInAndTheDefaultStaysWIDE(t *testing.T) {
	d, ctx, doc, root := verbatimFixture(t)
	f1 := mkFact(t, d, ctx, doc, root, "memory/fact/1", "Claim one.", "quote one", "supported")
	mkIdentityNode(t, d, ctx, doc, root, f1, "object:thing-one", "thing one")

	titles := func(call string) []string {
		var out []string
		for _, f := range mustDef(t, d, ctx, call)["facts"].([]any) {
			out = append(out, fmt.Sprint(atPath(f, "title")))
		}
		slices.Sort(out)
		return out
	}
	if got, want := titles(`{"op":"list_facts","scope":"user"}`), []string{"Claim one.", "thing one"}; !slices.Equal(got, want) {
		t.Errorf("default list_facts = %q, want %q (sync needs both)", got, want)
	}
	if got, want := titles(`{"op":"list_facts","scope":"user","claims_only":true}`), []string{"Claim one."}; !slices.Equal(got, want) {
		t.Errorf("claims_only = %q, want %q", got, want)
	}
}
