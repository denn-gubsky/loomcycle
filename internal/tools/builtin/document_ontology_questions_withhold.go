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
	res, err := d.query(ctx, key, `SELECT id FROM chunks WHERE document_id = ?`, docID)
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

// questionShadowCols are the columns by which a document-plane table names a chunk.
// chunks names it by id too.
var questionShadowCols = []string{"chunk_id", "from_id", "to_id", "root_chunk_id", "parent_id"}

// questionShadows builds the views a raw query_chunks SELECT runs under (RFC GQ P7.2):
// every table of the document plane that names a chunk, shadowed by a view without
// the rows naming a withheld one, so those rows are physically absent from what the
// caller's SQL reads — whatever it derives from them (substr, lower, a concatenation,
// a COUNT). Release bodies are keyed by hash, so they lose the bodies a withheld
// chunk's release entries point at. The tables are read from the plane's catalog at
// the call, so a table a later build adds is shadowed when it names a chunk by one of
// questionShadowCols. nil when nothing is withheld.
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
	catalog := `SELECT m.name, p.name FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table'`
	if d.docSQL().Tier() == "postgres" {
		catalog = `SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = current_schema()`
	}
	res, err := d.query(ctx, key, catalog)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		return nil, errors.New("the document plane's catalog is larger than one read returns")
	}
	cols := map[string]map[string]bool{}
	for _, r := range res.Rows {
		t, c := strings.ToLower(asStr(r[0])), strings.ToLower(asStr(r[1]))
		if cols[t] == nil {
			cols[t] = map[string]bool{}
		}
		cols[t][c] = true
	}
	var views []sqlmem.ShadowView
	for table, cs := range cols {
		var conds []string
		if table == "chunks" && cs["id"] {
			conds = append(conds, "id NOT IN "+in)
		}
		for _, c := range questionShadowCols {
			if cs[c] {
				conds = append(conds, "("+c+" IS NULL OR CAST("+c+" AS TEXT) NOT IN "+in+")")
			}
		}
		if table == "ontology_release_bodies" && cs["sha"] && cols["ontology_release_entries"]["body_sha"] {
			conds = append(conds, "") // filled below: it names the entries table through base
		}
		if len(conds) == 0 {
			continue
		}
		table, conds := table, conds
		views = append(views, sqlmem.ShadowView{Name: table, Select: func(base func(string) string) string {
			parts := make([]string, 0, len(conds))
			for _, c := range conds {
				if c == "" {
					c = "sha NOT IN (SELECT body_sha FROM " + base("ontology_release_entries") + " WHERE chunk_id IN " + in + ")"
				}
				parts = append(parts, c)
			}
			return "SELECT * FROM " + base(table) + " WHERE " + strings.Join(parts, " AND ")
		}})
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Name < views[j].Name })
	return views, nil
}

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
