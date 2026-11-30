package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC GQ P7.2, owner ruling Q1 — the ontology's Questions subtree is left out of every
// Document read off the operator plane, and the operator plane still sees it.
//
// Two kinds of test per read path. Through Execute, end to end, with the operator's pair.
// Through rawDispatch, which skips Execute's row backstop (filterRows), so a test of a
// path that filters before it cuts its page fails when that path's own filter is gone.

// withholdQuestionMD is the concept ontology with a Questions section: one group, one
// question whose body embeds as the query does.
const withholdQuestionMD = conceptOntologyMD + "\n## Questions\n@section questions\n\n" +
	"### Risk\n\n#### What is the risk note policy?\nrisk note\n@expect key policy:risk\n"

type withholdFixture struct {
	*conceptFixture
	t *testing.T
	d *Document
	// q is the question, group its group heading, header the section header;
	// ontology the ontology document.
	q, group, header, ontology string
	// plain ("risk") and twin ("risk note", the question's own words) are ordinary
	// tenant chunks; far is a chunk only the question cites.
	plain, twin, far, plainDoc string
}

func newWithholdFixture(t *testing.T, d *Document, base context.Context) *withholdFixture {
	t.Helper()
	cf := newConceptFixtureMD(t, d, base, withholdQuestionMD)
	read, ok := d.tenantOntologyRead(cf.operator)
	if !ok || len(read.Questions) != 1 {
		t.Fatalf("questions = %+v", read.Questions)
	}
	f := &withholdFixture{conceptFixture: cf, t: t, d: d, q: read.Questions[0].ChunkID,
		header: read.SectionChunks[memrank.SectionQuestions], ontology: read.DocumentID}
	for id := range read.questionChunks {
		if id != f.q && id != f.header {
			f.group = id
		}
	}
	f.plainDoc = cf.doc("tenant", "/kb/plain")
	mk := func(title, body string) string {
		return cf.c.exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": f.plainDoc,
			"title": title, "body": body})["id"].(string)
	}
	f.plain, f.twin, f.far = mk("Plain", "risk"), mk("Twin", "risk note"), mk("Far", "unrelated")
	cf.link("link_chunks", f.plain, f.q, "cites")
	cf.link("link_chunks", f.q, f.far, "cites")
	return f
}

// exec runs v through Execute as ctx; the answer, and the refusal text.
func (f *withholdFixture) exec(ctx context.Context, v map[string]any) (map[string]any, tools.Result) {
	f.t.Helper()
	if _, ok := v["scope"]; !ok {
		v["scope"] = "tenant"
	}
	b, _ := json.Marshal(v)
	return docExec(f.t, f.d, ctx, string(b))
}

// rawDispatch runs v as Execute dispatches it, with the call's withholding on ctx, but
// without the row backstop Execute applies after it.
func (f *withholdFixture) rawDispatch(ctx context.Context, v map[string]any) map[string]any {
	f.t.Helper()
	v["scope"] = "tenant"
	b, _ := json.Marshal(v)
	var in docInput
	if err := json.Unmarshal(b, &in); err != nil {
		f.t.Fatal(err)
	}
	key, mscope, err := f.d.resolveScope(ctx, "tenant")
	if err != nil {
		f.t.Fatal(err)
	}
	w, err := f.d.questionWithholdingFor(ctx, key)
	if err != nil || !w.active() {
		f.t.Fatalf("withholding = %v, %v; want the questions withheld", w, err)
	}
	res, err := f.d.dispatch(withQuestionWithholding(ctx, w), key, mscope, in, b)
	if err != nil || res.IsError {
		f.t.Fatalf("%v: %v %s", v["op"], err, res.Text)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(res.Text), &out)
	return out
}

// mentions reports whether the answer names any chunk of the Questions subtree.
func (f *withholdFixture) mentions(text string) bool {
	return strings.Contains(text, f.q) || strings.Contains(text, f.group) || strings.Contains(text, f.header) ||
		strings.Contains(strings.ToLower(text), "risk note policy") || strings.Contains(text, "@expect")
}

func rowIDs(out map[string]any, key, field string) []string {
	var ids []string
	for _, h := range anyList(out[key]) {
		if m, ok := h.(map[string]any); ok {
			id, _ := m[field].(string)
			ids = append(ids, id)
		}
	}
	return ids
}

func withholdBothTiers(t *testing.T, fn func(t *testing.T, f *withholdFixture)) {
	t.Helper()
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		fn(t, newWithholdFixture(t, d, base))
	})
}

// TestWithheldQuestions_SearchRanksWithoutThem: off the operator plane the question is
// not a hit, and is left out before the page is cut — a one-hit page holds the next
// best chunk, not nothing. The operator's search still finds it first.
func TestWithheldQuestions_SearchRanksWithoutThem(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		q := map[string]any{"op": "search", "scope": "tenant", "query": "risk note policy", "limit": 1}
		if ids, _ := f.search(f.operator, copyMap(q)); len(ids) == 0 || ids[0] != f.q {
			t.Fatalf("the operator's first hit = %v, want the question %s", ids, f.q)
		}
		raw := f.rawDispatch(f.reader, copyMap(q))
		if ids := rowIDs(raw, "chunks", "chunk_id"); len(ids) != 1 || ids[0] == f.q {
			t.Errorf("a reader's one-hit page = %v, want one hit that is not the question", ids)
		}
		_, text := f.search(f.reader, map[string]any{"op": "search", "scope": "tenant", "query": "risk note", "annotations": "include"})
		if f.mentions(text) {
			t.Errorf("a reader's search names the questions: %s", text)
		}
	})
}

// TestWithheldQuestions_RelatedNeverNamesThem: the question is never a neighbour, and
// asking for its neighbours answers as for a chunk that does not exist.
func TestWithheldQuestions_RelatedNeverNamesThem(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		q := map[string]any{"op": "related", "scope": "tenant", "id": f.twin, "limit": 1}
		if ids, _ := f.search(f.operator, copyMap(q)); len(ids) == 0 || ids[0] != f.q {
			t.Fatalf("the operator's nearest neighbour of the twin = %v, want the question", ids)
		}
		if ids := rowIDs(f.rawDispatch(f.reader, copyMap(q)), "related", "chunk_id"); len(ids) != 1 || ids[0] == f.q {
			t.Errorf("a reader's nearest neighbour = %v, want one that is not the question", ids)
		}
		_, asked := f.exec(f.reader, map[string]any{"op": "related", "id": f.q})
		_, absent := f.exec(f.reader, map[string]any{"op": "related", "id": strings.Repeat("0", 32)})
		if asked.Text != absent.Text {
			t.Errorf("related of the question = %s, of a chunk that does not exist = %s", asked.Text, absent.Text)
		}
		_, byRel := f.search(f.reader, map[string]any{"op": "related", "scope": "tenant", "related_to": f.plain, "walk": "all"})
		if f.mentions(byRel) {
			t.Errorf("related_to names the question: %s", byRel)
		}
	})
}

// TestWithheldQuestions_GraphRecallNeitherStartsFromNorWalksThroughThem.
func TestWithheldQuestions_GraphRecallNeitherStartsFromNorWalksThroughThem(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		walk := map[string]any{"op": "graph_recall", "seed_ids": []string{f.plain}, "hops": 2, "walk": "all"}
		op, _ := f.exec(f.operator, copyMap(walk))
		if got := rowIDs(op, "chunks", "id"); !contains(got, f.q) || !contains(got, f.far) {
			t.Fatalf("the operator's walk = %v, want the question and what it cites", got)
		}
		got := rowIDs(f.rawDispatch(f.reader, copyMap(walk)), "chunks", "id")
		if contains(got, f.q) || contains(got, f.far) {
			t.Errorf("a reader's walk = %v: it reached the question, or walked through it", got)
		}
		seeded := f.rawDispatch(f.reader, map[string]any{"op": "graph_recall", "seed_ids": []string{f.q}})
		absent := f.rawDispatch(f.reader, map[string]any{"op": "graph_recall", "seed_ids": []string{strings.Repeat("0", 32)}})
		if b1, b2 := withholdJSON(seeded), withholdJSON(absent); b1 != b2 {
			t.Errorf("a walk from the question = %s, from a chunk that does not exist = %s", b1, b2)
		}
	})
}

// TestWithheldQuestions_QueryChunksLeavesThemOut: the structured filter leaves the
// Questions subtree out before its LIMIT.
func TestWithheldQuestions_QueryChunksLeavesThemOut(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		q := map[string]any{"op": "query_chunks", "document_id": f.ontology}
		op, _ := f.exec(f.operator, copyMap(q))
		if !contains(rowIDs(op, "chunks", "id"), f.q) {
			t.Fatal("the operator's query_chunks does not list the question")
		}
		raw := f.rawDispatch(f.reader, copyMap(q))
		if got := rowIDs(raw, "chunks", "id"); contains(got, f.q) || contains(got, f.group) || contains(got, f.header) || len(got) == 0 {
			t.Errorf("a reader's query_chunks = %v", got)
		}
	})
}

// TestWithheldQuestions_RawSQLAnswersWithoutThem: the knowledge base's code agents read
// through raw query_chunks SQL, so with a Questions section present those reads still
// answer — the same statements the bundle sends (sqlLiveParts, sqlChunkMeta,
// sqlChunkClass, the per-document COUNT) — and no row names a question, by id or by its
// exact title or body. The operator plane still reads them.
func TestWithheldQuestions_RawSQLAnswersWithoutThem(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		read, _ := f.d.tenantOntologyRead(f.operator)
		lit := func(ids ...string) string { return "'" + strings.Join(ids, "', '") + "'" }
		kb := map[string]string{
			"sqlLiveParts": "SELECT id, COALESCE(anchor, ''), COALESCE(stable_id, '') FROM chunks WHERE document_id = " +
				lit(f.ontology) + " AND id <> " + lit(read.RootChunkID) + " AND invalid_at IS NULL ORDER BY id",
			"sqlChunkMeta": "SELECT id, document_id, COALESCE(anchor, ''), COALESCE(stable_id, ''), COALESCE(invalid_at, 0) " +
				"FROM chunks WHERE id IN (" + lit(f.q, f.plain, f.group) + ")",
			"sqlChunkClass": "SELECT c.id, COALESCE(c.type, ''), CASE WHEN COALESCE(m.subject, '') <> '' THEN 1 ELSE 0 END " +
				"FROM chunks c LEFT JOIN chunk_memory_meta m ON m.chunk_id = c.id WHERE c.id IN (" + lit(f.q, f.plain) + ")",
			"count":     "SELECT document_id, COUNT(*) FROM chunks WHERE document_id IN (" + lit(f.ontology, f.plainDoc) + ") AND invalid_at IS NULL GROUP BY document_id",
			"titles":    "SELECT title FROM chunks WHERE document_id = " + lit(f.ontology),
			"revisions": "SELECT body FROM chunk_revisions",
		}
		for name, sql := range kb {
			v := map[string]any{"op": "query_chunks", "sql": sql}
			_, r := f.exec(f.reader, copyMap(v))
			if r.IsError {
				t.Errorf("%s: a reader's raw sql was refused: %s", name, r.Text)
				continue
			}
			if f.mentions(r.Text) {
				t.Errorf("%s: a reader's rows name a question: %s", name, r.Text)
			}
			switch name {
			case "sqlLiveParts", "sqlChunkMeta", "sqlChunkClass", "count":
				if !strings.Contains(r.Text, `"rows":[[`) {
					t.Errorf("%s: a reader's answer has no rows: %s", name, r.Text)
				}
			}
			if name == "sqlChunkMeta" && !strings.Contains(r.Text, f.plain) {
				t.Errorf("sqlChunkMeta: a reader lost the ordinary chunk: %s", r.Text)
			}
			if name == "sqlLiveParts" || name == "sqlChunkMeta" || name == "titles" || name == "revisions" {
				if _, o := f.exec(f.operator, copyMap(v)); o.IsError || !(strings.Contains(o.Text, f.q) || strings.Contains(o.Text, "risk note policy") ||
					strings.Contains(o.Text, "@expect key policy:risk")) {
					t.Errorf("%s: the operator's rows lack the question: %s", name, o.Text)
				}
			}
		}
	})
}

// TestWithheldQuestions_RawSQLDerivedValuesDoNotReachThem: what an answer-side filter
// cannot see — a substring, a case fold, a concatenation of a question's title or body,
// and a COUNT over its rows — finds nothing, because the rows are absent from what the
// statement reads (the tables are shadowed). The operator's same statements find them.
func TestWithheldQuestions_RawSQLDerivedValuesDoNotReachThem(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		for name, sql := range map[string]string{
			"substr":          "SELECT substr(title, 1, 200) FROM chunks",
			"lower":           "SELECT lower(title) FROM chunks",
			"concatenation":   "SELECT '<' || title || '>' FROM chunks",
			"revision substr": "SELECT substr(body, 2, 200) FROM chunk_revisions",
			"release bodies":  "SELECT substr(body, 2, 200) FROM ontology_release_bodies",
		} {
			v := map[string]any{"op": "query_chunks", "sql": sql}
			if name == "release bodies" {
				takeRelease(t, f.d, f.operator, OntologyReleaseConfirm)
			}
			_, r := f.exec(f.reader, copyMap(v))
			if r.IsError || f.mentions(r.Text) {
				t.Errorf("%s: a reader's answer = %s", name, r.Text)
			}
			if _, o := f.exec(f.operator, copyMap(v)); o.IsError || !(strings.Contains(strings.ToLower(o.Text), "risk note policy") ||
				strings.Contains(o.Text, "@expect")) {
				t.Errorf("%s: the operator's answer lacks the question: %s", name, o.Text)
			}
		}
		count := map[string]any{"op": "query_chunks", "sql": "SELECT COUNT(*) FROM chunks WHERE document_id = '" + f.ontology + "'"}
		n := func(ctx context.Context) int {
			out, r := f.exec(ctx, copyMap(count))
			rows := anyList(out["rows"])
			if r.IsError || len(rows) != 1 {
				t.Fatalf("count: %s", r.Text)
			}
			v, _ := strconv.Atoi(fmt.Sprint(anyList(rows[0])[0]))
			return v
		}
		if op, rd := n(f.operator), n(f.reader); rd != op-3 {
			t.Errorf("COUNT of the ontology's chunks: reader %d, operator %d; want the header, group and question (3) not counted", rd, op)
		}
	})
}

// TestWithheldQuestions_RawSQLCannotNameATablePastItsShadow: a schema-qualified
// shadowed table, the engine's column statistics, and on postgres a function that runs
// SQL given as text, are refused while anything is withheld; the operator plane, with
// nothing withheld, keeps the qualified name.
func TestWithheldQuestions_RawSQLCannotNameATablePastItsShadow(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		refused := []string{
			"SELECT title FROM main.chunks",
			`SELECT title FROM "main"."chunks"`,
			"SELECT c.title FROM main . chunks c",
			"SELECT body FROM main.chunk_revisions",
			"SELECT title FROM main/* x */./* y */chunks",
			"SELECT title FROM main -- x\n.chunks",
		}
		if f.d.docSQL().Tier() == "postgres" {
			out, r := f.exec(f.operator, map[string]any{"op": "query_chunks", "sql": "SELECT current_schema()"})
			schema := fmt.Sprint(anyList(anyList(out["rows"])[0])[0])
			if r.IsError || schema == "" {
				t.Fatalf("current_schema: %s", r.Text)
			}
			refused = append(refused,
				`SELECT title FROM "`+schema+`".chunks`,
				`SELECT title FROM "`+schema+`"."chunks"`,
				`SELECT body FROM "`+schema+`" . chunk_revisions`,
				"SELECT most_common_vals::text FROM pg_stats",
				"SELECT query_to_xml('SELECT title FROM chunks', true, false, '')",
				`SELECT "table_to_xml"('chunks', true, false, '')`)
		} else {
			refused = append(refused,
				"SELECT title FROM [main].[chunks]",
				"SELECT title FROM `main`.`chunks`",
				"SELECT title FROM 'main'.'chunks'",
				"SELECT title FROM MAIN.CHUNKS",
				"SELECT * FROM sqlite_stat1")
		}
		for _, sql := range refused {
			if _, r := f.exec(f.reader, map[string]any{"op": "query_chunks", "sql": sql}); !r.IsError || f.mentions(r.Text) {
				t.Errorf("%s: a reader's answer = %s, want a refusal", sql, r.Text)
			}
		}
		if f.d.docSQL().Tier() != "postgres" {
			if _, o := f.exec(f.operator, map[string]any{"op": "query_chunks", "sql": "SELECT title FROM main.chunks"}); o.IsError || !strings.Contains(o.Text, "risk note policy") {
				t.Errorf("the operator's qualified read = %s", o.Text)
			}
		}
	})
}

// TestWithheldQuestions_EveryPlaneTableIsReviewed: every table of the document plane
// is on the reviewed allowlist (filtered or open) of what a raw query_chunks may read
// while questions are withheld. A table a later build adds is shown empty until it is
// reviewed, and this test fails until then; a listed table no longer in the plane
// fails it too, so the lists stay the plane.
func TestWithheldQuestions_EveryPlaneTableIsReviewed(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		takeRelease(t, f.d, f.operator, OntologyReleaseConfirm)
		key, _, err := f.d.resolveScope(f.operator, "tenant")
		if err != nil {
			t.Fatal(err)
		}
		cols, err := f.d.planeColumns(f.operator, key)
		if err != nil {
			t.Fatal(err)
		}
		for table := range cols {
			_, filtered := questionShadowFiltered[table]
			if !filtered && !questionShadowOpen[table] {
				t.Errorf("table %s is on neither questionShadowFiltered nor questionShadowOpen: review what it holds of a chunk", table)
			}
		}
		for table := range questionShadowFiltered {
			if cols[table] == nil {
				t.Errorf("questionShadowFiltered lists %s, which the plane does not hold", table)
			}
		}
		for table := range questionShadowOpen {
			if cols[table] == nil {
				t.Errorf("questionShadowOpen lists %s, which the plane does not hold", table)
			}
		}
	})
}

// TestWithheldQuestions_RawSQLReleasesEvidenceAndRulingsLeaveThemOut: text that holds a
// question without naming its chunk — a release's whole-document Markdown, an evidence
// quote and a ruling item of a statement with a question at one end — is absent from a
// raw read off the operator plane, and present on it.
func TestWithheldQuestions_RawSQLReleasesEvidenceAndRulingsLeaveThemOut(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		takeRelease(t, f.d, f.operator, OntologyReleaseConfirm)
		edge, _ := f.c.exec(map[string]any{"op": "link_chunks", "scope": "tenant", "from_id": f.plain, "to_id": f.q,
			"kind": "related", "evidence": []map[string]any{{"chunk_id": f.plain, "quote": "risk"}}})["id"].(string)
		if edge == "" {
			t.Fatal("no statement")
		}
		key, _, _ := f.d.resolveScope(f.operator, "tenant")
		if err := f.d.exec(f.operator, key, `INSERT INTO statement_ruling_items (ruling_id, edge_id, prior, fingerprint) VALUES ('r1', ?, 'proposed', '')`, edge); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ sql, mark string }{
			{"SELECT export_md FROM ontology_releases", "risk note policy"},
			{"SELECT edge_id, quote FROM chunk_edge_evidence", edge},
			{"SELECT edge_id FROM statement_ruling_items", edge},
		} {
			v := map[string]any{"op": "query_chunks", "sql": c.sql}
			if _, o := f.exec(f.operator, copyMap(v)); o.IsError || !strings.Contains(o.Text, c.mark) {
				t.Fatalf("%s: the operator's answer lacks %s: %s", c.sql, c.mark, o.Text)
			}
			if _, r := f.exec(f.reader, copyMap(v)); r.IsError || strings.Contains(r.Text, c.mark) || f.mentions(r.Text) {
				t.Errorf("%s: a reader's answer = %s", c.sql, r.Text)
			}
		}
	})
}

// TestWithheldQuestions_RawSQLUnreviewedTableIsEmpty: a table no review has listed is
// read empty off the operator plane while questions are withheld (fail closed); the
// operator reads its rows.
func TestWithheldQuestions_RawSQLUnreviewedTableIsEmpty(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		key, _, _ := f.d.resolveScope(f.operator, "tenant")
		if _, err := f.d.docSQL().Exec(f.operator, key, `CREATE TABLE zz_unreviewed (title TEXT)`, nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := f.d.exec(f.operator, key, `INSERT INTO zz_unreviewed (title) VALUES (?)`, "What is the risk note policy?"); err != nil {
			t.Fatal(err)
		}
		v := map[string]any{"op": "query_chunks", "sql": "SELECT title FROM zz_unreviewed"}
		if _, o := f.exec(f.operator, copyMap(v)); o.IsError || !strings.Contains(o.Text, "risk note policy") {
			t.Fatalf("the operator's answer = %s", o.Text)
		}
		if _, r := f.exec(f.reader, copyMap(v)); r.IsError || f.mentions(r.Text) {
			t.Errorf("a reader's answer = %s, want no rows", r.Text)
		}
	})
}

// TestWithheldQuestions_RawSQLCannotReadTheFileBeneathItsTables: the engine tables
// that read the scope's file beneath its tables — raw pages (sqlite_dbpage, whose
// bytes hold a question's title), page stats (dbstat), statistics, the schema catalogs
// (which during a shadowed read hold the views' withheld ids) and the pragma functions
// — are refused off the operator plane while questions are withheld; on postgres the
// file-reading functions are refused by the statement floor.
func TestWithheldQuestions_RawSQLCannotReadTheFileBeneathItsTables(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		refused := []string{"SELECT pg_read_binary_file('PG_VERSION')"}
		if f.d.docSQL().Tier() != "postgres" {
			refused = []string{
				"SELECT data FROM sqlite_dbpage",
				`SELECT data FROM "SQLITE_DBPAGE"('main')`,
				"SELECT name, pageno, payload FROM dbstat",
				"SELECT name FROM sqlite_dbstat",
				"SELECT sql FROM sqlite_master",
				"SELECT sql FROM sqlite_schema",
				"SELECT sql FROM sqlite_temp_master",
				"SELECT * FROM pragma_table_info('chunks')",
			}
		}
		for _, sql := range refused {
			if _, r := f.exec(f.reader, map[string]any{"op": "query_chunks", "sql": sql}); !r.IsError {
				t.Errorf("%s: a reader's answer = %s, want a refusal", sql, r.Text)
			}
		}
	})
}

// TestWithheldQuestions_RawSQLFTSTablesAreListedAndEmpty: an FTS5 table's own name and
// its shadow tables (_content, _data, ...) are ordinary tables in the catalog, so they
// are listed and, unreviewed, read empty off the operator plane — or, for a shadow
// table, whose name sqlite reserves against the view, refused; the operator reads the
// text.
func TestWithheldQuestions_RawSQLFTSTablesAreListedAndEmpty(t *testing.T) {
	d, base, _ := documentFixture(t)
	f := newWithholdFixture(t, d, base)
	key, _, _ := d.resolveScope(f.operator, "tenant")
	if _, err := d.docSQL().Exec(f.operator, key, `CREATE VIRTUAL TABLE zz_fts USING fts5(body)`, nil, 0); err != nil {
		t.Skipf("fts5 is not available here: %v", err)
	}
	if err := d.exec(f.operator, key, `INSERT INTO zz_fts (body) VALUES (?)`, "What is the risk note policy?"); err != nil {
		t.Fatal(err)
	}
	cols, err := d.planeColumns(f.operator, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"zz_fts", "zz_fts_content", "zz_fts_data"} {
		if cols[table] == nil {
			t.Errorf("the catalog does not list %s", table)
		}
		// A shadow table's name is reserved, so sqlite refuses a view of that name: a
		// read naming one fails before it runs. Either way nothing of it is read.
		v := map[string]any{"op": "query_chunks", "sql": "SELECT * FROM " + table}
		if _, r := f.exec(f.reader, copyMap(v)); f.mentions(r.Text) || !r.IsError && strings.Contains(r.Text, `"rows":[[`) {
			t.Errorf("%s: a reader's answer = %s, want no rows or a refusal", table, r.Text)
		}
	}
	if _, o := f.exec(f.operator, map[string]any{"op": "query_chunks", "sql": "SELECT body FROM zz_fts"}); o.IsError || !strings.Contains(o.Text, "risk note policy") {
		t.Errorf("the operator's answer = %s", o.Text)
	}
}

// TestWithheldQuestions_GetEdgeOfTheirStatementIsNotFound: a statement with a question
// at either end answers as a statement that does not exist; the operator reads it.
func TestWithheldQuestions_GetEdgeOfTheirStatementIsNotFound(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		edges, _ := f.exec(f.operator, map[string]any{"op": "get_edges", "document_id": f.plainDoc})
		var stmt string
		for _, e := range anyList(edges["edges"]) {
			if m, _ := e.(map[string]any); m["to_id"] == f.q {
				stmt, _ = m["id"].(string)
			}
		}
		if stmt == "" {
			t.Fatalf("no statement to the question among %v", edges)
		}
		if _, o := f.exec(f.operator, map[string]any{"op": "get_edge", "id": stmt}); o.IsError {
			t.Fatalf("the operator's get_edge: %s", o.Text)
		}
		absent := strings.Repeat("0", 32)
		_, got := f.exec(f.reader, map[string]any{"op": "get_edge", "id": stmt})
		_, want := f.exec(f.reader, map[string]any{"op": "get_edge", "id": absent})
		if !got.IsError || strings.ReplaceAll(got.Text, stmt, "<id>") != strings.ReplaceAll(want.Text, absent, "<id>") {
			t.Errorf("a reader's get_edge of the question's statement = %s\nof one that does not exist = %s", got.Text, want.Text)
		}
	})
}

// TestWithheldQuestions_GraphSnapshotLeavesThemAndTheirRelationsOut.
func TestWithheldQuestions_GraphSnapshotLeavesThemAndTheirRelationsOut(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		q := map[string]any{"op": "graph_snapshot", "document_ids": []string{f.ontology, f.plainDoc}}
		_, op := f.exec(f.operator, copyMap(q))
		if !strings.Contains(op.Text, f.q) {
			t.Fatalf("the operator's snapshot lacks the question: %s", op.Text)
		}
		_, rd := f.exec(f.reader, copyMap(q))
		if rd.IsError || f.mentions(rd.Text) {
			t.Errorf("a reader's snapshot names the questions: %s", rd.Text)
		}
		var snap struct {
			Edges struct {
				Ids []string `json:"ids"`
			} `json:"edges"`
		}
		_ = json.Unmarshal([]byte(rd.Text), &snap)
		var opSnap = snap
		_ = json.Unmarshal([]byte(op.Text), &opSnap)
		if len(snap.Edges.Ids) >= len(opSnap.Edges.Ids) {
			t.Errorf("a reader's snapshot keeps %d relations, the operator's %d; the question's two must go",
				len(snap.Edges.Ids), len(opSnap.Edges.Ids))
		}
	})
}

// TestWithheldQuestions_ByIdReadsAnswerAsForAChunkThatDoesNotExist: get_chunk,
// lineage, history, get_version, diff, get_asset and list_tags of a question answer
// exactly as they answer for an id no chunk has — not a refusal of their own.
func TestWithheldQuestions_ByIdReadsAnswerAsForAChunkThatDoesNotExist(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		absent := strings.Repeat("0", 32)
		for _, v := range []map[string]any{
			{"op": "get_chunk"}, {"op": "lineage"}, {"op": "history"},
			{"op": "get_version", "revision": 1}, {"op": "diff", "from_revision": 1, "to_revision": 1},
			{"op": "get_asset"}, {"op": "list_tags"}, {"op": "unlinked_mentions"},
		} {
			ask := func(ctx context.Context, id string) string {
				w := copyMap(v)
				w["id"] = id
				_, r := f.exec(ctx, w)
				return strings.ReplaceAll(r.Text, id, "<id>")
			}
			if got, want := ask(f.reader, f.q), ask(f.reader, absent); got != want {
				t.Errorf("%s of the question = %s\nof a chunk that does not exist = %s", v["op"], got, want)
			}
			if v["op"] == "get_chunk" || v["op"] == "lineage" || v["op"] == "history" {
				if got := ask(f.operator, f.q); got == ask(f.operator, absent) {
					t.Errorf("the operator's %s of the question reads as no chunk: %s", v["op"], got)
				}
			}
		}
	})
}

// TestWithheldQuestions_ExportsLeaveTheSectionOut: export_md and export_canvas of the
// ontology document read it without the Questions section.
func TestWithheldQuestions_ExportsLeaveTheSectionOut(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		for _, op := range []string{"export_md", "export_canvas"} {
			v := map[string]any{"op": op, "document_id": f.ontology}
			_, o := f.exec(f.operator, copyMap(v))
			if !strings.Contains(o.Text, f.q) {
				t.Fatalf("the operator's %s lacks the question: %s", op, o.Text)
			}
			_, r := f.exec(f.reader, copyMap(v))
			if r.IsError || f.mentions(r.Text) || strings.Contains(r.Text, "@section questions") {
				t.Errorf("a reader's %s holds the Questions section: %s", op, r.Text)
			}
			if !strings.Contains(r.Text, "Provision") {
				t.Errorf("a reader's %s lost the rest of the ontology: %s", op, r.Text)
			}
		}
	})
}

// TestWithheldQuestions_RelationsToThemAreNotListed: get_edges and backlinks of an
// ordinary chunk leave out its relation to a question.
func TestWithheldQuestions_RelationsToThemAreNotListed(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		for _, v := range []map[string]any{
			{"op": "get_edges", "document_id": f.plainDoc},
			{"op": "backlinks", "id": f.far},
		} {
			_, o := f.exec(f.operator, copyMap(v))
			if !strings.Contains(o.Text, f.q) {
				t.Fatalf("the operator's %s lacks the question's relation: %s", v["op"], o.Text)
			}
			if _, r := f.exec(f.reader, copyMap(v)); r.IsError || f.mentions(r.Text) {
				t.Errorf("a reader's %s names the question: %s", v["op"], r.Text)
			}
		}
	})
}

// TestWithheldQuestions_AnnotationInputsLeaveTheSectionOut: the ontology root's
// annotation inputs list its children; the Questions header is not one of them.
func TestWithheldQuestions_AnnotationInputsLeaveTheSectionOut(t *testing.T) {
	withholdBothTiers(t, func(t *testing.T, f *withholdFixture) {
		v := map[string]any{"op": "annotation_inputs", "document_id": f.ontology}
		_, o := f.exec(f.operator, copyMap(v))
		if !strings.Contains(o.Text, f.header) {
			t.Fatalf("the operator's inputs lack the Questions header: %s", o.Text)
		}
		annotator := tools.UpdateRunPolicy(f.reader, func(p *tools.RunPolicy) {
			p.StatementMethods = append(p.StatementMethods, annotationGrant)
		})
		raw := f.rawDispatch(annotator, copyMap(v))
		if b := withholdJSON(raw); strings.Contains(b, f.header) || !strings.Contains(b, "Classes") {
			t.Errorf("a reader's inputs = %s", b)
		}
	})
}

// TestWithheldQuestions_UserScopeIsUntouched: nothing is withheld outside the tenant
// scope, where the ontology does not live.
func TestWithheldQuestions_UserScopeIsUntouched(t *testing.T) {
	d, base, _ := documentFixture(t)
	f := newWithholdFixture(t, d, base)
	key, _, err := d.resolveScope(f.reader, "user")
	if err != nil {
		t.Fatal(err)
	}
	if w, err := d.questionWithholdingFor(f.reader, key); err != nil || w.active() {
		t.Errorf("user scope withholding = %+v, %v; want none", w, err)
	}
	tkey, _, _ := d.resolveScope(f.operator, "tenant")
	if w, err := d.questionWithholdingFor(f.operator, tkey); err != nil || w.active() {
		t.Errorf("the operator plane's withholding = %+v, %v; want none", w, err)
	}
}

// TestWithheldQuestions_RowFilterKeepsNumbersAsWritten: the row backstop drops rows
// naming a withheld chunk and leaves every other value byte-exact — a unix-nano
// instant does not pass through a float64.
func TestWithheldQuestions_RowFilterKeepsNumbersAsWritten(t *testing.T) {
	w := &questionWithholding{chunks: map[string]bool{"q1": true}}
	in := `{"chunks":[{"chunk_id":"q1"},{"chunk_id":"c2","valid_at":1747180800123456789}],"n":2}`
	got := w.filterRows(tools.Result{Text: in}).Text
	if strings.Contains(got, "q1") || !strings.Contains(got, "1747180800123456789") {
		t.Errorf("filtered = %s", got)
	}
	if same := w.filterRows(tools.Result{Text: `{"chunks":[{"chunk_id":"c2"}]}`}).Text; same != `{"chunks":[{"chunk_id":"c2"}]}` {
		t.Errorf("an answer with nothing withheld was rewritten: %s", same)
	}
}

func copyMap(v map[string]any) map[string]any {
	out := make(map[string]any, len(v))
	for k, x := range v {
		out[k] = x
	}
	return out
}

func withholdJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
