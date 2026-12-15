package builtin

// document_ontology_questions_withhold.go — the Questions subtree of the tenant ontology
// is left out of every Document read off the operator plane (RFC GQ P7.2, owner ruling
// Q1, 2026-11-30). Prompts and describe_ontology never show questions; without this,
// search, related, graph_recall, by-id reads and exports of the ontology document would
// still hand them to any run reading the tenant scope.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// questionWithholding is what one Document call off the operator plane is not shown of
// the tenant ontology's Questions subtree. The zero value withholds nothing.
type questionWithholding struct {
	chunks map[string]bool
}

// withholdsEither reports whether either end of a statement is withheld.
func (w *questionWithholding) withholdsEither(s statementRow) bool {
	return w.withholds(s.FromID) || w.withholds(s.ToID)
}

// withholds reports whether the chunk is part of the Questions subtree withheld from
// this caller. Nil-safe.
func (w *questionWithholding) withholds(chunkID string) bool {
	return w != nil && chunkID != "" && w.chunks[chunkID]
}

func (w *questionWithholding) active() bool { return w != nil && len(w.chunks) > 0 }

type questionWithholdingKey struct{}

// withQuestionWithholding stamps the call's withholding on ctx, for the primitive chunk
// lookups (getChunkRow) and the read paths that filter before they cut a page.
func withQuestionWithholding(ctx context.Context, w *questionWithholding) context.Context {
	if !w.active() {
		return ctx
	}
	return context.WithValue(ctx, questionWithholdingKey{}, w)
}

// questionWithholdingOf is the call's withholding, nil when nothing is withheld.
func questionWithholdingOf(ctx context.Context) *questionWithholding {
	w, _ := ctx.Value(questionWithholdingKey{}).(*questionWithholding)
	return w
}

// questionWithholdingFor decides what this call is not shown: the Questions subtree of
// the tenant ontology, for a call on the tenant scope that is not the operator plane.
// Read from the cached ontology read, so a call pays the read's fingerprint and nothing
// more.
//
// FAILS CLOSED. When the ontology cannot be read, or was read only in part (a body that
// could not be read may be the section header's, and then no subtree is known), every
// chunk of the ontology document is withheld from this call instead.
func (d *Document) questionWithholdingFor(ctx context.Context, key sqlmem.ScopeKey) (*questionWithholding, error) {
	if key.Scope != "tenant" || tools.IsOperatorPlane(ctx) || d.Store == nil || d.SqlMem == nil {
		return nil, nil
	}
	read, ok := d.tenantOntologyRead(ctx)
	if ok && !read.partial {
		if len(read.questionChunks) == 0 {
			return nil, nil
		}
		return &questionWithholding{chunks: read.questionChunks}, nil
	}
	docID, err := d.resolveOntologyID(ctx, key)
	if err != nil {
		return nil, err
	}
	if docID == "" {
		return nil, nil
	}
	res, err := d.query(ctx, key, `SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?`, docID)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		return nil, errors.New("the ontology document holds more chunks than one read returns, so the chunks to withhold are not known")
	}
	w := &questionWithholding{chunks: make(map[string]bool, len(res.Rows))}
	for _, r := range res.Rows {
		if len(r) > 0 {
			w.chunks[asStr(r[0])] = true
		}
	}
	return w, nil
}

// withheldIDPrefix makes a withheld chunk's id one no chunk has: a lookup by it finds
// nothing, so the op answers exactly as it answers for a chunk that does not exist.
const withheldIDPrefix = "withheld:"

// visibleChunkID is the id an op looks a chunk up by: the id itself, or, when this call
// may not see the chunk, an id that names none.
func visibleChunkID(ctx context.Context, id string) string {
	if questionWithholdingOf(ctx).withholds(id) {
		return withheldIDPrefix + id
	}
	return id
}

// ids is the withheld set, sorted, for a query's NOT IN or a search's exclude list.
func (w *questionWithholding) ids() []string {
	if !w.active() {
		return nil
	}
	out := make([]string, 0, len(w.chunks))
	for id := range w.chunks {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// without drops the withheld ids from a list of chunk ids.
func (w *questionWithholding) without(ids []string) []string {
	if !w.active() {
		return ids
	}
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if !w.chunks[id] {
			kept = append(kept, id)
		}
	}
	return kept
}

// narrow folds the withheld chunks into a search's id lists, which the store applies
// before its LIMIT, so the page is the one the caller would get if they did not exist.
// An allowlist loses them (none: nothing it named is left, and an empty allowlist would
// mean every chunk); otherwise they join the denylist.
func (w *questionWithholding) narrow(ids, excludeIDs []string) (outIDs, outExclude []string, none bool) {
	if !w.active() {
		return ids, excludeIDs, false
	}
	if len(ids) > 0 {
		kept := w.without(ids)
		return kept, excludeIDs, len(kept) == 0
	}
	return nil, append(append([]string(nil), excludeIDs...), w.ids()...), false
}

// withheldRowKeys are the fields by which a row of an answer names a chunk.
var withheldRowKeys = []string{"chunk_id", "id", "from_id", "to_id", "from_chunk_id", "to_chunk_id", "target_chunk_id"}

// filterRows drops, anywhere in a JSON answer, each object in a list that names a
// withheld chunk by one of withheldRowKeys: the backstop for every listing (search's
// expanded and annotation rows, related, graph_recall, edges, statements, facts,
// annotations). Columnar answers (graph_snapshot) are filtered where they are built;
// dropping an element of a column here would misalign it. Numbers are kept as written
// (UseNumber): a unix-nano instant does not survive a float64.
func (w *questionWithholding) filterRows(res tools.Result) tools.Result {
	if !w.active() || res.IsError || res.Text == "" {
		return res
	}
	dec := json.NewDecoder(strings.NewReader(res.Text))
	dec.UseNumber()
	var body any
	if err := dec.Decode(&body); err != nil {
		return res // not a JSON answer: nothing in it is a row
	}
	changed := false
	var walk func(v any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				t[k] = walk(x)
			}
		case []any:
			kept := t[:0]
			for _, x := range t {
				if m, ok := x.(map[string]any); ok && w.namesWithheld(m) {
					changed = true
					continue
				}
				kept = append(kept, walk(x))
			}
			return kept
		}
		return v
	}
	body = walk(body)
	if !changed {
		return res
	}
	out, err := json.Marshal(body)
	if err != nil {
		return errFrom("Document: withhold the ontology's questions: "+err.Error(), err)
	}
	res.Text = string(out)
	return res
}

// shadowFilter is one reviewed table's view while questions are withheld: the columns
// it shows (default every one) and the rows (default every one).
type shadowFilter struct {
	// where builds the row condition; in is the withheld ids as a SQL list, edges the
	// ids of the statements with a withheld end (a subquery), base a real table.
	where func(in, edges string, base func(string) string) string
	// blank names the columns shown as NULL, every row: text that contains withheld
	// chunks without naming them by id (a release's whole-document Markdown).
	blank []string
}

func notIn(col string) func(in, _ string, _ func(string) string) string {
	return func(in, _ string, _ func(string) string) string { return col + " NOT IN " + in }
}

// questionShadowFiltered is the REVIEWED allowlist of document-plane tables a raw
// query_chunks SELECT may read while questions are withheld, each with what keeps the
// withheld chunks out of it. Reviewed by what each table holds of a chunk:
// its id, its text (chunks.title, revision bodies, release entries and bodies,
// annotations, evidence quotes, asset descriptions), or a statement that has a
// withheld end (evidence and ruling items name the statement, not the chunk, so they
// are filtered through the statement's ends).
var questionShadowFiltered = map[string]shadowFilter{
	"chunks":                  {where: notIn("id")},
	"chunk_revisions":         {where: notIn("chunk_id")},
	"chunk_tags":              {where: notIn("chunk_id")},
	"chunk_layout":            {where: notIn("chunk_id")},
	"chunk_assets":            {where: notIn("chunk_id")},
	"chunk_memory_meta":       {where: notIn("chunk_id")},
	"chunk_projection":        {where: notIn("chunk_id")},
	"chunk_projection_anchor": {where: notIn("chunk_id")},
	"chunk_annotations":       {where: notIn("chunk_id")},
	"document_renders":        {where: notIn("root_chunk_id")},
	// Import proposals' chunk ids (document_import_scheme_into.go): scheme-document
	// chunks today, filtered all the same in case an import ever names an ontology one.
	"scheme_imports": {where: notIn("chunk_id")},
	"chunk_edges": {where: func(in, _ string, _ func(string) string) string {
		return "from_id NOT IN " + in + " AND to_id NOT IN " + in
	}},
	"chunk_edge_evidence": {where: func(in, edges string, _ func(string) string) string {
		return "(chunk_id IS NULL OR chunk_id NOT IN " + in + ") AND edge_id NOT IN (" + edges + ")"
	}},
	"statement_ruling_items": {where: func(_, edges string, _ func(string) string) string {
		return "edge_id NOT IN (" + edges + ")"
	}},
	"ontology_release_entries": {where: func(in, _ string, _ func(string) string) string {
		return "chunk_id NOT IN " + in + " AND (parent_id IS NULL OR parent_id NOT IN " + in + ")"
	}},
	"ontology_release_bodies": {where: func(in, _ string, base func(string) string) string {
		return "sha NOT IN (SELECT body_sha FROM " + base("ontology_release_entries") + " WHERE chunk_id IN " + in + ")"
	}},
	// A sync binding's base (RFC IC): a part's local chunk id, and its text by
	// hash. A base taken from a document holding a question names its chunk.
	"document_sync_base": {where: func(in, _ string, _ func(string) string) string {
		return "(chunk_id IS NULL OR chunk_id NOT IN " + in + ")"
	}},
	"document_sync_base_text": {where: func(in, _ string, base func(string) string) string {
		return "sha NOT IN (SELECT text_sha FROM " + base("document_sync_base") + " WHERE chunk_id IN " + in + ")"
	}},
	// A conflict record (RFC IC P3) holds a part's chunk id and both its texts.
	"document_sync_conflicts": {where: func(in, _ string, _ func(string) string) string {
		return "(chunk_id IS NULL OR chunk_id NOT IN " + in + ")"
	}},
	// A release's export_md is the whole ontology document as Markdown, Questions
	// section included: blanked, its other columns kept.
	"ontology_releases": {blank: []string{"export_md"}},
	// A document release's statements (RFC IB review point 9). A take refuses the
	// ontology's documents, but a statement leaving the set can end on a question, and
	// an operator's take records that end's title; a statement whose live row has a
	// withheld end, or whose live evidence quotes a withheld chunk, is left out too.
	"document_release_edges": {where: func(in, edges string, base func(string) string) string {
		return "(external_id IS NULL OR external_id NOT IN " + in + ") AND edge_id NOT IN (" + edges + ")" +
			" AND edge_id NOT IN (SELECT edge_id FROM " + base("chunk_edge_evidence") + " WHERE chunk_id IN " + in + ")"
	}},
}

// questionShadowOpen is the REVIEWED list of document-plane tables that hold nothing of
// a chunk of the ontology document — no chunk id, no chunk text — and are read as they
// are. A table on neither list is shown empty (fail closed), and
// TestWithheldQuestions_EveryPlaneTableIsReviewed fails until it is put on one.
var questionShadowOpen = map[string]bool{
	"documents": true, "document_tags": true, "document_roles": true, "document_leases": true,
	"document_moves": true, "chunk_types": true, "chunk_projection_basis": true, "ontology_jobs": true,
	"subject_key_aliases": true, "statement_rulings": true, "measure_points": true,
	"measure_point_terms": true, "node_definitions": true, "node_stats": true,
	// A lens's basis (RFC HU P4): its name, hashes and vectors, no chunk id or text.
	"lens_basis": true,
	// A lens's document map (RFC HU P6): a basis of numbers, and per document of the
	// map's corpus, which never holds the ontology document, a place; no chunk id or text.
	"lens_projection": true, "lens_projection_basis": true,
	// Document releases (RFC IB): take_release refuses the tenant ontology and its
	// scheme documents, so their rows, bodies and assets hold no chunk of it. Their
	// statements are filtered (document_release_edges above).
	"document_releases": true, "document_release_rows": true, "document_release_bodies": true,
	"document_release_assets": true,
	// A sync binding (RFC IC) names a document, a source and a remote reference,
	// never a chunk or its text.
	"document_sync_bindings": true,
	// A folder binding (RFC IC Q7) names a Path folder, a source and a
	// repository directory.
	"document_sync_folders": true,
	// A draft's clusters (RFC HU P5): the chunk ids of a draft document under
	// /taxonomies/.drafts, never the ontology's, its members' document ids and a
	// centroid; no text.
	"taxonomy_draft_clusters": true,
}

// questionShadows builds the views a raw query_chunks SELECT runs under (RFC GQ P7.2):
// EVERY table of the document plane, as its catalog lists it at the call, is replaced
// by a view — a filtered one from questionShadowFiltered, the table as it is from
// questionShadowOpen, an empty one otherwise — so the withheld chunks are physically
// absent from whatever the caller's SQL reads or derives (substr, lower, a
// concatenation, a COUNT), and sqlmem refuses naming any of these tables qualified.
// nil when nothing is withheld.
func (d *Document) questionShadows(ctx context.Context, key sqlmem.ScopeKey) ([]sqlmem.ShadowView, error) {
	w := questionWithholdingOf(ctx)
	if !w.active() {
		return nil, nil
	}
	ids := w.ids()
	for _, id := range ids {
		if !isHexID(id) {
			return nil, fmt.Errorf("a withheld chunk id %q is not an id", id)
		}
	}
	in := "('" + strings.Join(ids, "', '") + "')"
	cols, err := d.planeColumns(ctx, key)
	if err != nil {
		return nil, err
	}
	views := make([]sqlmem.ShadowView, 0, len(cols))
	for table, cs := range cols {
		table, cs := table, cs
		views = append(views, sqlmem.ShadowView{Name: table, Select: func(base func(string) string) string {
			if questionShadowOpen[table] {
				return "SELECT * FROM " + base(table)
			}
			f, ok := questionShadowFiltered[table]
			if !ok {
				return "SELECT * FROM " + base(table) + " WHERE 1 = 0"
			}
			list := "*"
			if len(f.blank) > 0 {
				parts := make([]string, 0, len(cs))
				for _, c := range cs {
					if contains(f.blank, c) {
						parts = append(parts, "CAST(NULL AS TEXT) AS "+c)
					} else {
						parts = append(parts, c)
					}
				}
				list = strings.Join(parts, ", ")
			}
			q := "SELECT " + list + " FROM " + base(table)
			if f.where != nil {
				edges := "SELECT id FROM " + base("chunk_edges") + " WHERE from_id IN " + in + " OR to_id IN " + in
				q += " WHERE " + f.where(in, edges, base)
			}
			return q
		}})
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Name < views[j].Name })
	return views, nil
}

// planeColumns is the document plane's catalog: each table with its columns in order.
func (d *Document) planeColumns(ctx context.Context, key sqlmem.ScopeKey) (map[string][]string, error) {
	catalog := `SELECT m.name, p.name FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table' ORDER BY m.name, p.cid`
	if d.docSQL().Tier() == "postgres" {
		catalog = `SELECT table_name, column_name FROM information_schema.columns
			WHERE table_schema = current_schema() ORDER BY table_name, ordinal_position`
	}
	res, err := d.query(ctx, key, catalog)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		return nil, errors.New("the document plane's catalog is larger than one read returns")
	}
	cols := map[string][]string{}
	for _, r := range res.Rows {
		t, c := strings.ToLower(asStr(r[0])), strings.ToLower(asStr(r[1]))
		if !shadowIdentRe.MatchString(t) || !shadowIdentRe.MatchString(c) {
			return nil, fmt.Errorf("the document plane holds a table or column %s.%s that is not a plain name", t, c)
		}
		cols[t] = append(cols[t], c)
	}
	return cols, nil
}

// shadowIdentRe: a catalog name interpolated into a view is a plain identifier.
var shadowIdentRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// isHexID: a chunk id, 32 hex digits — the only thing interpolated into a view.
func isHexID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// rawSQLRows is defence in depth behind the shadow views, never the control: a row of
// a raw query_chunks answer whose cell is a withheld chunk's id is dropped.
func rawSQLRows(ctx context.Context, rows [][]any) [][]any {
	w := questionWithholdingOf(ctx)
	if !w.active() {
		return rows
	}
	kept := make([][]any, 0, len(rows))
	for _, r := range rows {
		drop := false
		for _, cell := range r {
			if w.chunks[asStr(cell)] {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, r)
		}
	}
	return kept
}

func (w *questionWithholding) namesWithheld(m map[string]any) bool {
	for _, k := range withheldRowKeys {
		if id, ok := m[k].(string); ok && w.chunks[id] {
			return true
		}
	}
	return false
}
