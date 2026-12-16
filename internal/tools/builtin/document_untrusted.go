package builtin

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// document_untrusted.go — which Document ops return stored content the model
// must read as data, not instructions (F-7). A chunk body, a title, a
// statement, an annotation or a path name may have been written by an earlier
// run that a fetched page steered; in the tenant scope every agent reads it.
// The loop fences such a result in what it sends the model
// (tools.UntrustedResultTool); the tool's output is not changed.
//
// The rule: every op that reads the store is fenced, conditional reads
// (find_duplicates, resolve_anchor, node_stats, classify) included, since
// what they return is drawn from stored text. A write returns what it did
// (ids, counts, the caller's own input), not another run's text: not fenced.
// A test checks every op of the schema enum is in this table.

// untrustedOp is one op's class and the reason for it.
type untrustedOp struct {
	fenced bool
	why    string
}

var (
	docStored = untrustedOp{fenced: true, why: "returns stored document content (bodies, titles, names, statements, annotations, labels) a run may have written"}
	docWrite  = untrustedOp{why: "a write: returns ids, counts and the caller's own input, not another run's text"}
)

var documentUntrustedOps = map[string]untrustedOp{
	"create_document":       docWrite,
	"get_document":          docStored,
	"documents_summary":     docStored,
	"query_documents":       docStored,
	"graph_snapshot":        docStored,
	"delete_document":       docWrite,
	"restore_document":      docWrite,
	"list_deleted":          docStored,
	"set_path":              docWrite,
	"copy_documents":        docWrite,
	"move_documents":        docWrite,
	"take_release":          docWrite,
	"list_releases":         docStored,
	"get_release":           docStored,
	"release_snapshot":      docStored,
	"release_diff":          docStored,
	"delete_release":        docWrite,
	"find_duplicates":       docStored,
	"mark_source":           docWrite,
	"create_chunk":          docWrite,
	"propose_entity":        docWrite,
	"import_scheme":         docWrite,
	"propose_subject":       docWrite,
	"judge_fact":            docWrite,
	"upsert_chunk":          docWrite,
	"get_chunk":             docStored,
	"lineage":               docStored,
	"update_chunk":          docWrite,
	"delete_chunk":          docWrite,
	"supersede_chunk":       docWrite,
	"graph_recall":          docStored,
	"list_facts":            docStored,
	"verbatim_answer":       docStored,
	"verification_stats":    docStored,
	"remember":              docWrite,
	"move_chunk":            docWrite,
	"reorder_chunk":         docWrite,
	"link_chunks":           docWrite,
	"unlink_chunks":         docWrite,
	"get_edges":             docStored,
	"get_edge":              docStored,
	"propose_statement":     docWrite,
	"accept_statement":      docWrite,
	"reject_statement":      docWrite,
	"list_statements":       docStored,
	"judge_statements":      docWrite,
	"maintain_statement":    docWrite,
	"resolve_anchor":        docStored,
	"lease":                 docWrite,
	"release":               docWrite,
	"set_annotation":        docWrite,
	"get_annotation":        docStored,
	"annotation_inputs":     docStored,
	"list_annotations":      docStored,
	"delete_annotation":     docWrite,
	"describe_ontology":     docStored,
	"ontology_signals":      docStored,
	"node_stats":            docStored,
	clusterOp:               docStored,
	clusterEditOp:           docStored,
	"measure":               docStored,
	"effective_policy":      docStored,
	"memberships":           docStored,
	"place":                 docStored,
	"extract_citations":     docStored,
	"classify":              docStored,
	"accept_classification": docWrite,
	"query_chunks":          docStored,
	"add_tags":              docWrite,
	"remove_tags":           docWrite,
	"list_tags":             docStored,
	"define_type":           docWrite,
	"list_types":            docStored,
	"set_asset":             docWrite,
	"get_asset":             docStored,
	"export_md":             docStored,
	"import_md":             docWrite,
	"export_canvas":         docStored,
	"import_canvas":         docWrite,
	"history":               docStored,
	"get_version":           docStored,
	"diff":                  docStored,
	"backlinks":             docStored,
	"search":                docStored,
	"related":               docStored,
	"unlinked_mentions":     docStored,
	"set_remote":            docWrite,
	"sync":                  docWrite,
	"unbind":                docWrite,
	"list_bindings":         docStored,
	"get_binding":           docStored,
	"list_conflicts":        docStored,
	"resolve_conflict":      docWrite,
	"diff_remote":           docStored,
}

// UntrustedResult implements tools.UntrustedResultTool. An input that does not
// decode, or an unknown op, is fenced: the call fails anyway, and when in
// doubt the model reads data as data.
func (d *Document) UntrustedResult(raw json.RawMessage) (string, bool) {
	return opUntrusted("Document", documentUntrustedOps, raw)
}

// opUntrusted classifies a call of an op-dispatched tool by its table. The
// label is "<Tool> <op>" for a known op, so it never carries input text.
func opUntrusted(tool string, table map[string]untrustedOp, raw json.RawMessage) (string, bool) {
	var in struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return tool, true
	}
	c, ok := table[in.Op]
	if !ok {
		return tool, true
	}
	return tool + " " + in.Op, c.fenced
}

var _ tools.UntrustedResultTool = (*Document)(nil)
