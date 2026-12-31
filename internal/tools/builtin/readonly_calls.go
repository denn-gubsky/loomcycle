package builtin

import (
	"encoding/json"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC FY Part A: a member reaches another subject's Path tree and documents
// off a run only through a rule that lets it browse that subject, and a
// browse is a read. The off-run routes ask these before such a call, so a
// browse grant never becomes write or delete access.
//
// Both are explicit lists of the ops that only read: every op a tool
// dispatches is on its read-only list or on its write list
// (TestDocumentCallReadsOnly_EveryOpIsClassified,
// TestPathCallReadsOnly_EveryOpIsClassified), so a new op is a write until
// someone decides otherwise.

// documentReadOnlyCall is the subset of a Document call's input a read-only
// condition reads.
type documentReadOnlyCall struct {
	Op                string `json:"op"`
	Write             string `json:"write"`
	CreatePlaceholder bool   `json:"create_placeholder"`
	Propose           bool   `json:"propose"`
	Mode              string `json:"mode"`
}

// documentReadOnlyOps are the Document ops that change nothing, each with the
// condition under which it does not (nil: always).
var documentReadOnlyOps = map[string]func(documentReadOnlyCall) bool{
	"get_document":       nil,
	"list_deleted":       nil,
	"list_releases":      nil,
	"get_release":        nil,
	"release_snapshot":   nil,
	"release_diff":       nil,
	"list_bindings":      nil,
	"get_binding":        nil,
	"list_conflicts":     nil,
	"documents_summary":  nil,
	"query_documents":    nil,
	"graph_snapshot":     nil,
	"get_chunk":          nil,
	"lineage":            nil,
	"graph_recall":       nil,
	"verbatim_answer":    nil,
	"verification_stats": nil,
	"list_facts":         nil,
	"get_edges":          nil,
	"get_edge":           nil,
	"list_statements":    nil,
	"describe_ontology":  nil,
	"ontology_signals":   nil,
	"effective_policy":   nil,
	"memberships":        nil,
	"place":              nil,
	"extract_citations":  nil,
	"query_chunks":       nil,
	"list_tags":          nil,
	"list_types":         nil,
	"get_asset":          nil,
	"export_md":          nil,
	"export_canvas":      nil,
	"history":            nil,
	"get_annotation":     nil,
	"annotation_inputs":  nil,
	"list_annotations":   nil,
	"get_version":        nil,
	"diff":               nil,
	"backlinks":          nil,
	"search":             nil,
	"related":            nil,
	"unlinked_mentions":  nil,
	"diff_remote":        nil,
	// classify proposes what it finds unless write is "report".
	"classify": func(in documentReadOnlyCall) bool { return in.Write == "report" },
	// resolve_anchor files a placeholder document when asked to.
	"resolve_anchor": func(in documentReadOnlyCall) bool { return !in.CreatePlaceholder },
	// find_duplicates files a proposal per pair when propose is true.
	"find_duplicates": func(in documentReadOnlyCall) bool { return !in.Propose },
	// node_stats stores what it computes with mode compute, and modes misfits, assign and
	// split with propose file proposals; without propose they write nothing.
	"node_stats": func(in documentReadOnlyCall) bool { return in.Mode != "compute" && !in.Propose },
	"measure":    nil,
}

// documentWriteOps are the Document ops that change something. copy and move
// are asked `read` of the access-control rules but write every target (and
// move removes the source); judge_statements rules on what it judges.
var documentWriteOps = map[string]bool{
	"create_document": true, "delete_document": true, "restore_document": true, "set_path": true,
	"copy_documents": true, "move_documents": true, "mark_source": true,
	"take_release": true, "delete_release": true,
	"create_chunk": true, "update_chunk": true, "delete_chunk": true, "move_chunk": true, "reorder_chunk": true,
	"upsert_chunk": true, "supersede_chunk": true, "remember": true, "judge_fact": true,
	"propose_entity": true, "import_scheme": true, "propose_subject": true,
	"link_chunks": true, "unlink_chunks": true,
	"propose_statement": true, "accept_statement": true, "reject_statement": true,
	"judge_statements": true, "maintain_statement": true,
	"lease": true, "release": true, "accept_classification": true,
	"set_annotation": true, "delete_annotation": true, "cluster": true, "cluster_edit": true,
	"add_tags": true, "remove_tags": true, "define_type": true, "set_asset": true,
	"import_md": true, "import_canvas": true, "set_remote": true, "sync": true, "unbind": true, "resolve_conflict": true,
}

// DocumentCallReadsOnly reports whether a Document call reads and changes
// nothing: its op is on documentReadOnlyOps and the op's condition holds. An
// op on neither list, or input that is not an object, is not a read.
func DocumentCallReadsOnly(input json.RawMessage) bool {
	var in documentReadOnlyCall
	if json.Unmarshal(input, &in) != nil {
		return false
	}
	return in.readsOnly()
}

// documentOpReadsOnly is DocumentCallReadsOnly of a call already decoded.
func documentOpReadsOnly(in docInput) bool {
	return documentReadOnlyCall{Op: in.Op, Write: in.Write, CreatePlaceholder: in.CreatePlaceholder,
		Propose: in.Propose, Mode: in.Mode}.readsOnly()
}

func (in documentReadOnlyCall) readsOnly() bool {
	cond, ok := documentReadOnlyOps[in.Op]
	if !ok {
		return false
	}
	return cond == nil || cond(in)
}

// pathReadOnlyOps / pathWriteOps split the Path tool's ops: resolve, ls and
// stat ask `read` (pathtool.go); mkdir, mv and rm ask `write`.
var (
	pathReadOnlyOps = map[string]bool{"resolve": true, "ls": true, "stat": true}
	pathWriteOps    = map[string]bool{"mkdir": true, "mv": true, "rm": true}
)

// PathCallReadsOnly reports whether a Path call reads and changes nothing.
func PathCallReadsOnly(input json.RawMessage) bool {
	var in struct {
		Op string `json:"op"`
	}
	if json.Unmarshal(input, &in) != nil {
		return false
	}
	return pathReadOnlyOps[in.Op]
}

// RFC JN: a run that keeps one copy of a repeated call (`context.evict.
// duplicates_changed`) takes a newer result as the replacement of an earlier
// one only for a call that reads. These say which calls do, through
// tools.ReadOnlyCaller. A tool not listed here is taken to write: evicting the
// first answer of a call that acted would lose it, while keeping two results
// of a read only costs context.
var (
	_ tools.ReadOnlyCaller = (*Document)(nil)
	_ tools.ReadOnlyCaller = (*Path)(nil)
	_ tools.ReadOnlyCaller = (*Memory)(nil)
	_ tools.ReadOnlyCaller = (*Read)(nil)
	_ tools.ReadOnlyCaller = (*Grep)(nil)
	_ tools.ReadOnlyCaller = (*Glob)(nil)
	_ tools.ReadOnlyCaller = (*Identity)(nil)
	_ tools.ReadOnlyCaller = (*History)(nil)
	_ tools.ReadOnlyCaller = (*Context)(nil)
)

// CallReadsOnly implements tools.ReadOnlyCaller.
func (d *Document) CallReadsOnly(input json.RawMessage) bool { return DocumentCallReadsOnly(input) }

// CallReadsOnly implements tools.ReadOnlyCaller.
func (p *Path) CallReadsOnly(input json.RawMessage) bool { return PathCallReadsOnly(input) }

// memoryStateReadOps are the Memory ops whose answer is a view of stored
// state. pending_drain is left out though no read-only scope refuses it: what
// it returns it hands to the caller to work off, so an earlier answer is not
// an older view of the same thing. So are sql_commit and sql_rollback, which
// end a transaction.
var memoryStateReadOps = []string{"get", "list", "search", "recall", "placement", "cursor_get", "cursor_scan", "sql_query"}

// CallReadsOnly implements tools.ReadOnlyCaller.
func (m *Memory) CallReadsOnly(input json.RawMessage) bool {
	return slices.Contains(memoryStateReadOps, callOp(input))
}

// CallReadsOnly implements tools.ReadOnlyCaller: Read only reads.
func (r *Read) CallReadsOnly(json.RawMessage) bool { return true }

// CallReadsOnly implements tools.ReadOnlyCaller: Grep only reads.
func (g *Grep) CallReadsOnly(json.RawMessage) bool { return true }

// CallReadsOnly implements tools.ReadOnlyCaller: Glob only reads.
func (g *Glob) CallReadsOnly(json.RawMessage) bool { return true }

// CallReadsOnly implements tools.ReadOnlyCaller: the directory is read-only.
func (i *Identity) CallReadsOnly(json.RawMessage) bool { return true }

// historyReadOps are the History ops that change nothing. rename, annotate,
// pin and archive write the chat's row; recap stores a summary; resume hands
// out a continuation.
var historyReadOps = []string{"list", "search", "get", "related", "window"}

// CallReadsOnly implements tools.ReadOnlyCaller.
func (h *History) CallReadsOnly(input json.RawMessage) bool {
	return slices.Contains(historyReadOps, callOp(input))
}

// contextActOps are the Context ops that do something: compact rewrites the
// history, evict asks for evictions, wait blocks. The rest report.
var contextActOps = []string{"compact", "evict", "wait"}

// CallReadsOnly implements tools.ReadOnlyCaller.
func (c *Context) CallReadsOnly(input json.RawMessage) bool {
	op := callOp(input)
	return op != "" && !slices.Contains(contextActOps, op)
}

func callOp(input json.RawMessage) string {
	var in struct {
		Op string `json:"op"`
	}
	if json.Unmarshal(input, &in) != nil {
		return ""
	}
	return in.Op
}
