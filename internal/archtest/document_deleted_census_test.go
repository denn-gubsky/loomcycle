//go:build !race

// Not under the race detector: each is one goroutine reading the source of the
// whole repository. CI runs them plain (scripts/ci/race-excluded-tests.sh).

package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// RFC HW P1a — the census of the document plane's reads.
//
// A deleted document or chunk keeps its rows until the retention sweep (RFC HW
// §3.1), so every read of `documents` and `chunks` must skip a row whose
// deleted_at is set. This census reads the SQL text of the repository (every Go
// string literal, with a `+` concatenation of literals joined into one
// statement) and fails when a statement names either table after FROM or JOIN
// without a `deleted_at IS NULL` condition on it, unless the statement is on
// deletedCensusAllowed with the reason it must see deleted rows.
//
// A statement that starts with DELETE is out of scope by rule: its subqueries
// pick the rows a hard removal takes, and a hard removal (purge, the sweep, the
// internal removals RFC HW Q11 keeps hard) must reach deleted rows too.

// deletedCensusAllowed lists the statements that read `documents` or `chunks`
// WITHOUT the filter, keyed by file base name and a snippet unique to the
// statement in that file. Each reason says why the statement must see deleted
// rows. An entry that no longer matches a statement fails the census, so the
// list cannot rot.
var deletedCensusAllowed = map[string]deletedCensusAllow{
	// Provisioning: column probes and migration backfills run before (or while) the
	// deleted_at columns are added, and a backfill brings every row up to shape.
	"document.go|SELECT type, status FROM documents WHERE 1=0":                             {why: "provisioning: a column probe"},
	"document.go|SELECT valid_at, invalid_at FROM chunks WHERE 1=0":                        {why: "provisioning: a column probe"},
	"document.go|FROM documents WHERE 1=0":                                                 {why: "provisioning: documentsHasColumn, a column probe"},
	"document.go|UPDATE documents SET type = (SELECT type FROM chunks WHERE chunks.id":     {why: "provisioning: backfills every row's type"},
	"document.go|UPDATE documents SET status = (SELECT status FROM chunks WHERE chunks.id": {why: "provisioning: backfills every row's status"},
	"document.go|UPDATE documents SET title = (SELECT c.title FROM chunks c":               {why: "provisioning: backfills every row's title"},
	"document_ontology_fields.go|SELECT identity_key FROM chunks WHERE 1=0":                {why: "provisioning: a column probe"},
	"document_editions.go|UPDATE chunks SET work_key = identity_key":                       {why: "provisioning: carries every row's work key"},
	"document_memory_filter.go|SELECT count(*) FROM chunks WHERE 1=0":                      {why: "a table probe that must not depend on a newer column"},
	"document_profile_cleanup.go|SELECT count(*) FROM documents":                           {why: "drop-empty-profiles: a deleted document can be restored, so a scope that has one is kept"},
	"document_path_listing.go|SELECT 1 FROM documents LIMIT 1":                             {why: "a table probe that must not depend on a newer column"},
	"pathrestore.go|SELECT 1 FROM documents WHERE id = ? LIMIT 1":                          {why: "snapshot restore: does the row exist at all; a deleted document's names are removed with it (RFC HW Q9)"},
	"document.go|UPDATE documents SET type = (SELECT type FROM chunks WHERE id = ?)":       {why: "mirrors a root chunk's own row onto its document row"},

	// The hard-delete cascade (purge, the sweep, the internal removals RFC HW Q11
	// keeps hard) must reach deleted rows too.
	"document.go|=SELECT id FROM chunks WHERE document_id = ?":                         {why: "removeDocumentChecked: the chunks a hard removal takes"},
	"document.go|{col} IN (SELECT id FROM chunks WHERE document_id = ?)":               {why: "removeDocumentChecked: the chunks a hard removal takes", n: 2},
	"document.go|from_id IN (SELECT id FROM chunks WHERE document_id = ?) OR to_id IN": {why: "removeDocumentChecked: the edges a hard removal takes"},
	"document.go|SELECT id FROM chunks WHERE parent_id = ?":                            {why: "deleteChunk: the subtree a removal takes"},
	"document.go|SELECT 1 FROM chunks WHERE id = ?":                                    {why: "update_chunk's race check: was the row removed during the write (existence, not liveness)"},
	"document_prune.go|=SELECT id FROM chunks":                                         {why: "PruneScopeChunks: the whole scope a hard removal takes"},
	"document_release_erasure.go|SELECT id FROM chunks WHERE document_id IN (":         {why: "release redaction: a deleted chunk of the erased document can still be recorded in a release or quoted in a recorded statement, so its id is erased too (RFC IB §3.6)"},
	"document_prune.go|chunk_id NOT IN (SELECT id FROM chunks WHERE document_id IN (":  {why: "the ontology's own chunks are kept out of the prune, deleted or not"},
	"document_prune.go|c.id <> d.root_chunk_id) = 0":                                   {why: "a dossier holding only deleted facts is not empty: they can be restored"},

	// Positions stay unique among siblings, deleted ones included, so a restored
	// chunk keeps its place.
	"document.go|SELECT position FROM chunks WHERE document_id = ? AND parent_id IS NULL ORDER BY position DESC": {why: "position allocation"},
	"document.go|SELECT position FROM chunks WHERE document_id = ? AND parent_id = ? ORDER BY position DESC":     {why: "position allocation"},
	"document_import_scheme_accept.go|SELECT coalesce(max(position), -1) FROM chunks WHERE parent_id = ?":        {why: "position allocation"},
	"document_subject_merge.go|SELECT coalesce(max(position), -1) FROM chunks WHERE parent_id = ?":               {why: "position allocation"},

	// Moving a subtree or merging a subject carries its deleted rows along, so a
	// restore finds them where their parent went.
	"document_fact_home.go|SELECT id FROM chunks WHERE parent_id = ?":                              {why: "moves a subtree, deleted rows included"},
	"document_subject_merge.go|SELECT id, parent_id FROM chunks WHERE document_id = ? AND id <> ?": {why: "merges a subject's chunks, deleted rows included"},

	// copy_documents and move_documents carry a document whole: its rows are read
	// with SELECT * (copyTable), so its deleted chunks travel with it, still marked.
	"document_copy.go|SELECT 1 FROM chunk_memory_meta m JOIN chunks c ON c.id = m.chunk_id":          {why: "copy: the document whole"},
	"document_copy.go|=SELECT id FROM chunks WHERE document_id = ?":                                  {why: "copy: the bodies of every row copied"},
	"document_copy.go|chunk_id IN (SELECT id FROM chunks WHERE document_id = ?)":                     {why: "copy: the side rows of every row copied"},
	"document_copy.go|FROM chunks WHERE document_id = ? AND":                                         {why: "copy: unique keys collide whether a holder is deleted or not"},
	"document_copy.go|SELECT document_id FROM chunks WHERE":                                          {why: "copy: unique keys collide whether a holder is deleted or not"},
	"document_copy.go|SELECT id, coalesce(type, '') FROM chunks WHERE id IN (":                       {why: "copy: the document whole"},
	"document_copy_settle.go|SELECT id, revision FROM chunks WHERE":                                  {why: "copy: settles every row copied", n: 2},
	"document_move.go|SELECT 1 FROM documents WHERE id = ? LIMIT 1":                                  {why: "move: an id is taken whether its holder is deleted or not", n: 2},
	"document_move.go|SELECT count(*) FROM chunks WHERE document_id = ?":                             {why: "move: verifies every row moved"},
	"document_move.go|SELECT count(*) FROM chunk_revisions WHERE chunk_id IN (SELECT id FROM chunks": {why: "move: verifies every row moved"},
	"document_move.go|SELECT count(*) FROM chunk_assets WHERE chunk_id IN (SELECT id FROM chunks":    {why: "move: verifies every row moved"},

	// The dead-link sweeper reasons about existence: a deleted chunk still owns its
	// body, side rows and edges until it is purged.
	"document_deadlink.go|NOT IN (SELECT id FROM chunks)":      {why: "dead-link: rows whose chunk is gone", n: 3},
	"document_deadlink.go|NOT IN (SELECT id FROM documents)":   {why: "dead-link: chunks whose document is gone"},
	"document_deadlink.go|SELECT id FROM chunks WHERE id > ?":  {why: "dead-link: every chunk that owns a body"},
	"document_deadlink.go|SELECT id FROM chunks WHERE id IN (": {why: "dead-link: which bodies still have a chunk"},

	// Ontology change plans, signals and jobs read through planQuery, which reads a
	// missing column as an empty answer: a filter would make a scope not yet at
	// this schema count nothing (fail open). A deleted row counted as resting is the
	// conservative answer, and the jobs rewrite deleted rows too, so a restore
	// brings a row back in the ontology's current terms.
	"document_ontology_plan_counts.go|":                                                  {why: "ontology plan counts (planQuery)"},
	"document_ontology_signals.go|":                                                      {why: "ontology signals (planQuery)"},
	"document_ontology_signals_fields.go|":                                               {why: "ontology signals (planQuery)"},
	"document_ontology_signals_maintain.go|":                                             {why: "ontology signals (planQuery)"},
	"document_ontology_rename_job.go|":                                                   {why: "ontology rename job: rewrites deleted rows too"},
	"document_ontology_rename_steps.go|":                                                 {why: "ontology rename job: rewrites deleted rows too"},
	"document_ontology_retag_job.go|":                                                    {why: "ontology retag job: rewrites deleted rows too"},
	"document_ontology_concept_merge.go|":                                                {why: "concept merge job (RFC HU): counts through planQuery, moves deleted rows' placements too, and allocates positions over every sibling"},
	"document_ontology_scheme_move.go|SELECT count(*) FROM chunks WHERE document_id = ?": {why: "scheme move: the target must hold no row at all"},

	// Unique keys: the index counts deleted rows, so the check must.
	"document_ontology_fields.go|WHERE c.identity_key = ? OR c.work_key = ? LIMIT 2": {why: "identity_key and work_key are unique over every row"},

	// An edge from another document: "not one of this document's chunks", deleted or not.
	"document_statements.go|AND e.from_id NOT IN (SELECT id FROM chunks WHERE document_id = ?)": {why: "export: inbound edges come from outside the document"},

	// FROM fragments joined into a statement elsewhere; the filter is in that
	// statement's own condition.
	"document_search_filter.go|=chunks c": {why: "searchFilterIDs: cond starts with c.deleted_at IS NULL"},
	"document_snapshot.go|=chunks c":      {why: "snapshotChunks: WHERE c.deleted_at IS NULL AND c.document_id IN"},

	// restore_document and list_deleted read and bring back deleted rows by design.
	"document_restore.go|":       {why: "restore and list_deleted (RFC HW P2)"},
	"document_purge_deleted.go|": {why: "the deleted sweep removes deleted rows for good (RFC HW P2)"},
	"document_ontology_guard.go|SELECT document_id FROM chunks WHERE id = ? LIMIT 1": {why: "the ontology guard asks which document a deleted chunk restore_document names belongs to"},

	// The raw-SQL shadow asks whether anything in the scope is deleted at all.
	"document_deleted.go|SELECT 1 FROM chunks WHERE deleted_at IS NOT NULL": {why: "asks whether any row is deleted"},

	// Soft delete itself (document_soft_delete.go) and the edge visibility.
	"document_soft_delete.go|SELECT 1 FROM chunks WHERE id = ? AND deleted_at IS NOT NULL":       {why: "chunkDeleted: is this chunk marked deleted"},
	"document_memory_filter.go|SELECT id FROM chunks WHERE deleted_at IS NOT NULL AND id IN (":   {why: "DeletedDocumentChunks: which Memory hits are deleted chunks (RFC HW Q13)"},
	"document_soft_delete.go|SELECT id FROM chunks WHERE document_id = ? AND deleted_at = ?":     {why: "lists the rows this delete just marked"},
	"document_statements.go|NOT EXISTS (SELECT 1 FROM chunks dx WHERE dx.deleted_at IS NOT NULL": {why: "edge visibility: an edge with a deleted end is hidden"},

	// A refusal guard: resolving a deleted chunk's document too refuses more,
	// never less (fail-closed). A program must not reach an ontology chunk
	// because it is soft-deleted; restore is not a program's op.
	"document_app_ontology.go|SELECT DISTINCT document_id FROM chunks WHERE id IN (": {why: "appTouchedDocs: the RFC IO ontology guard counts deleted chunks, fail-closed"},

	// Sent to a federation peer, which may run a schema without the column; the
	// peer hides its own deleted rows in its raw-SQL shadow.
	"document_sync.go|SELECT c.document_id FROM chunk_memory_meta m JOIN chunks c ON c.id = m.chunk_id WHERE m.natural_key": {why: "SQL sent to a peer"},
}

// deletedCensusAllow is why a statement may read deleted rows, and how many
// statements of its file the snippet names (0 means one). A snippet starting with
// "=" names a statement by its whole text.
type deletedCensusAllow struct {
	why string
	n   int
}

// deletedCensusSnippetMatches reports whether a statement is the one a snippet
// names: contained in its text, or, with a leading "=", its whole text.
func deletedCensusSnippetMatches(text, snippet string) bool {
	if exact, ok := strings.CutPrefix(snippet, "="); ok {
		return strings.TrimSpace(text) == exact
	}
	return strings.Contains(text, snippet)
}

// deletedCensusRefRe finds a table reference: FROM or JOIN, the table, and an
// optional alias. SQL in this repository writes keywords in upper case.
var deletedCensusRefRe = regexp.MustCompile(`\b(?:FROM|JOIN)\s+(documents|chunks)\b(?:\s+(?:AS\s+)?([A-Za-z_][A-Za-z0-9_]*))?`)

// deletedCensusFromFragRe finds a FROM clause built apart from its statement
// (`from := "chunks c"`, then "... FROM " + from + " WHERE ..."). The scan cannot
// see which statement it lands in, so every such fragment must be on
// deletedCensusAllowed, its reason naming where the filter is.
var deletedCensusFromFragRe = regexp.MustCompile(`^\s*(?:documents|chunks)\s+[a-z]\w*\s*(?:$|LEFT\b|JOIN\b)`)

// deletedCensusKeywords are words that can follow a table name and are not an alias.
var deletedCensusKeywords = map[string]bool{
	"WHERE": true, "JOIN": true, "LEFT": true, "INNER": true, "CROSS": true, "ON": true,
	"ORDER": true, "GROUP": true, "LIMIT": true, "UNION": true, "USING": true, "SET": true,
	"AS": true, "HAVING": true, "OFFSET": true, "EXCEPT": true, "INTERSECT": true,
	"WINDOW": true, "RETURNING": true, "NATURAL": true, "FULL": true, "RIGHT": true,
	"OUTER": true, "FOR": true, "AND": true, "OR": true, "VALUES": true,
}

type deletedCensusStmt struct {
	file string // slash path from the repository root
	line int
	text string
}

// deletedCensusStatements returns every SQL-bearing string of the repository's
// production Go code that names `documents` or `chunks` after FROM or JOIN.
func deletedCensusStatements(t *testing.T) []deletedCensusStmt {
	t.Helper()
	root := moduleRoot(t)
	fset := token.NewFileSet()
	var out []deletedCensusStmt
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			var visit func(n ast.Node) bool
			record := func(n ast.Node, text string) {
				if deletedCensusRefRe.MatchString(text) || deletedCensusFromFragRe.MatchString(text) {
					out = append(out, deletedCensusStmt{file: rel, line: fset.Position(n.Pos()).Line, text: text})
				}
			}
			visit = func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BinaryExpr:
					if x.Op != token.ADD {
						return true
					}
					var parts []string
					var rest []ast.Expr
					deletedCensusFlatten(x, &parts, &rest)
					record(x, strings.Join(parts, ""))
					for _, e := range rest {
						ast.Inspect(e, visit)
					}
					return false
				case *ast.BasicLit:
					if x.Kind == token.STRING {
						if s, err := strconv.Unquote(x.Value); err == nil {
							record(x, s)
						}
					}
				}
				return true
			}
			ast.Inspect(f, visit)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// deletedCensusFlatten joins a `+` chain: string literals by their text, any
// other operand as a {?} hole (its own literals are visited separately).
func deletedCensusFlatten(e ast.Expr, parts *[]string, rest *[]ast.Expr) {
	switch x := e.(type) {
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			deletedCensusFlatten(x.X, parts, rest)
			deletedCensusFlatten(x.Y, parts, rest)
			return
		}
	case *ast.ParenExpr:
		deletedCensusFlatten(x.X, parts, rest)
		return
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			if s, err := strconv.Unquote(x.Value); err == nil {
				*parts = append(*parts, s)
				return
			}
		}
	}
	*parts = append(*parts, "{?}")
	*rest = append(*rest, e)
}

// deletedCensusUnfiltered reports what in text lacks the filter: for each alias,
// the references beyond the `alias.deleted_at IS NULL` conditions; for the
// unaliased references, those beyond the bare or table-qualified conditions.
func deletedCensusUnfiltered(text string) []string {
	refs := map[string]int{}
	for _, m := range deletedCensusRefRe.FindAllStringSubmatch(text, -1) {
		alias := m[2]
		if alias == "" || deletedCensusKeywords[strings.ToUpper(alias)] {
			alias = ""
		}
		refs[alias]++
	}
	var missing []string
	for alias, n := range refs {
		var re *regexp.Regexp
		if alias == "" {
			re = regexp.MustCompile(`(?:\b(?:documents|chunks)\.|[^.\w])deleted_at IS NULL`)
		} else {
			re = regexp.MustCompile(`\b` + regexp.QuoteMeta(alias) + `\.deleted_at IS NULL`)
		}
		if got := len(re.FindAllString(text, -1)); got < n {
			name := alias
			if name == "" {
				name = "(unaliased)"
			}
			missing = append(missing, name+": "+strconv.Itoa(n)+" reference(s), "+strconv.Itoa(got)+" filter(s)")
		}
	}
	sort.Strings(missing)
	return missing
}

// TestDocumentDeletedCensus_EveryReadOfDocumentsAndChunksSkipsDeletedRows is the
// RFC HW §3.2 census: no read of the document plane can show a deleted row.
func TestDocumentDeletedCensus_EveryReadOfDocumentsAndChunksSkipsDeletedRows(t *testing.T) {
	stmts := deletedCensusStatements(t)
	if len(stmts) < 200 {
		t.Fatalf("census found only %d statements naming documents/chunks: the scan is broken", len(stmts))
	}
	// A snippet names ONE statement of its file, filtered or not: a snippet that also
	// matched a filtered statement could hide that statement losing its filter later.
	// An empty snippet allows a whole file.
	matches := map[string]int{}
	for _, s := range stmts {
		if strings.HasPrefix(strings.TrimSpace(s.text), "DELETE") {
			continue
		}
		for k := range deletedCensusAllowed {
			file, snippet, _ := strings.Cut(k, "|")
			if snippet != "" && file == filepath.Base(s.file) && deletedCensusSnippetMatches(s.text, snippet) {
				matches[k]++
			}
		}
	}
	for k, a := range deletedCensusAllowed {
		want := max(a.n, 1)
		if _, snippet, _ := strings.Cut(k, "|"); snippet != "" && matches[k] != want {
			t.Errorf("deletedCensusAllowed entry %q matches %d statements, want %d: make the snippet name them", k, matches[k], want)
		}
		if a.why == "" {
			t.Errorf("deletedCensusAllowed entry %q has no reason", k)
		}
	}
	used := map[string]bool{}
	var bad []string
	for _, s := range stmts {
		trimmed := strings.TrimSpace(s.text)
		if strings.HasPrefix(trimmed, "DELETE") {
			continue
		}
		missing := deletedCensusUnfiltered(s.text)
		if deletedCensusFromFragRe.MatchString(s.text) {
			missing = append(missing, "a FROM fragment built apart from its statement")
		}
		if len(missing) == 0 {
			continue
		}
		allowed := false
		for k := range deletedCensusAllowed {
			file, snippet, _ := strings.Cut(k, "|")
			if file == filepath.Base(s.file) && deletedCensusSnippetMatches(s.text, snippet) {
				used[k] = true
				allowed = true
			}
		}
		if !allowed {
			bad = append(bad, s.file+":"+strconv.Itoa(s.line)+" "+strings.Join(missing, "; ")+"\n\t"+deletedCensusOneLine(s.text))
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("a read of documents/chunks without deleted_at IS NULL (add the filter, or allow it with a reason in deletedCensusAllowed):\n%s", b)
	}
	for k := range deletedCensusAllowed {
		if !used[k] {
			t.Errorf("deletedCensusAllowed entry %q matches no unfiltered statement: remove it", k)
		}
	}
}

func deletedCensusOneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return s
}

// TestDocumentDeletedCensus_ScannerFindsAMissingFilter pins the scanner itself on
// minimal pairs, so a census that passes is not one that checks nothing.
func TestDocumentDeletedCensus_ScannerFindsAMissingFilter(t *testing.T) {
	cases := []struct {
		sql  string
		want bool // true = a filter is missing
	}{
		{`SELECT id FROM chunks WHERE document_id = ?`, true},
		{`SELECT id FROM chunks WHERE deleted_at IS NULL AND document_id = ?`, false},
		{`SELECT c.id FROM chunks c WHERE c.document_id = ?`, true},
		{`SELECT c.id FROM chunks c WHERE c.deleted_at IS NULL AND c.document_id = ?`, false},
		{`SELECT c.id FROM chunks c JOIN documents d ON d.id = c.document_id WHERE c.deleted_at IS NULL`, true},
		{`SELECT c.id FROM chunks c JOIN documents d ON d.id = c.document_id WHERE c.deleted_at IS NULL AND d.deleted_at IS NULL`, false},
		{`SELECT id FROM chunks WHERE deleted_at IS NULL AND parent_id IN (SELECT id FROM chunks WHERE document_id = ?)`, true},
		{`SELECT id FROM documents AS d WHERE d.deleted_at IS NULL`, false},
		{`SELECT id FROM chunks c WHERE x.deleted_at IS NULL`, true},
	}
	for _, c := range cases {
		if got := len(deletedCensusUnfiltered(c.sql)) > 0; got != c.want {
			t.Errorf("%q: missing=%v, want %v (%v)", c.sql, got, c.want, deletedCensusUnfiltered(c.sql))
		}
	}
}
