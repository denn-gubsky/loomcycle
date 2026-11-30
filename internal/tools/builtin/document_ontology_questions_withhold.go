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
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// questionWithholding is what one Document call off the operator plane is not shown of
// the tenant ontology's Questions subtree. The zero value withholds nothing.
type questionWithholding struct {
	chunks map[string]bool
	// questions are the question chunks among them, whose exact texts a raw SQL answer
	// is also filtered on (rawSQLRows). Empty in the fail-closed case, where the
	// whole ontology document is withheld and which chunks are questions is not known.
	questions []string
	// wholeDocument: the fail-closed case.
	wholeDocument bool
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
		w := &questionWithholding{chunks: read.questionChunks}
		for _, q := range read.Questions {
			w.questions = append(w.questions, q.ChunkID)
		}
		return w, nil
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
	w := &questionWithholding{chunks: make(map[string]bool, len(res.Rows)), wholeDocument: true}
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

// rawSQLRows filters the answer to a raw query_chunks SELECT. The SQL is the caller's,
// so the filter is on what came back, not on what was read: a row goes when any of its
// cells is a withheld chunk's id, or exactly a question's title or the body of any of
// its revisions (chunk_revisions keeps every body a question had).
//
// Not a view over the tables. A TEMP VIEW shadowing chunks needs a writable
// transaction on Postgres (raw reads run READ ONLY, the write backstop), and a
// schema-qualified name (main.chunks, <schema>.chunks) reads past it on both tiers.
//
// WHAT THIS DOES NOT CATCH, so what a raw SELECT can still learn: a value derived from
// a question's text (substr, lower, a concatenation, a hash), an aggregate over its rows
// (COUNT of the ontology document's chunks), and a group heading's title selected
// without its id. A row of another chunk whose cell equals a question's exact title is
// dropped too.
//
// In the fail-closed case (the ontology could not be read whole) which chunks are
// questions is not known, so their texts are not either: the raw read is refused.
func (d *Document) rawSQLRows(ctx context.Context, key sqlmem.ScopeKey, rows [][]any) ([][]any, error) {
	w := questionWithholdingOf(ctx)
	if !w.active() {
		return rows, nil
	}
	if w.wholeDocument {
		return nil, errors.New("the tenant ontology could not be read whole, so which of its chunks to leave out of a raw query is not known; try again")
	}
	texts := map[string]bool{}
	for start := 0; start < len(w.questions); start += questionTextBatch {
		batch := w.questions[start:min(start+questionTextBatch, len(w.questions))]
		ph, args := inPlaceholders(batch)
		res, err := d.query(ctx, key, `SELECT title FROM chunks WHERE id IN (`+ph+`)
			UNION SELECT body FROM chunk_revisions WHERE chunk_id IN (`+ph+`)`, append(args, args...)...)
		if err != nil {
			return nil, err
		}
		if res.Truncated {
			return nil, errors.New("the ontology's questions hold more text than one read returns, so a raw query cannot be filtered on it")
		}
		for _, r := range res.Rows {
			if t := asStr(r[0]); strings.TrimSpace(t) != "" {
				texts[t] = true
			}
		}
	}
	kept := make([][]any, 0, len(rows))
	for _, r := range rows {
		drop := false
		for _, cell := range r {
			if v := asStr(cell); w.chunks[v] || texts[v] {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, r)
		}
	}
	return kept, nil
}

// questionTextBatch bounds one IN list of question ids, small so one batch's distinct
// titles and revision bodies stay well under the SQL row cap (a cut batch refuses
// the raw read rather than filter on part of the text). At most
// MaxQuestionsPerSection / 20 = 10 reads, paid only by a raw query_chunks.
const questionTextBatch = 20

func (w *questionWithholding) namesWithheld(m map[string]any) bool {
	for _, k := range withheldRowKeys {
		if id, ok := m[k].(string); ok && w.chunks[id] {
			return true
		}
	}
	return false
}
