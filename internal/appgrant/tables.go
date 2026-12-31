package appgrant

// tables.go — what a workspace program may call, by tool and grant name
// (RFC IO §5, §6, and Amendment 1, which takes the build plan's §2.2
// classification as authoritative).
//
// Every builtin tool is in exactly one of three places: toolsForbidden,
// toolsUnsupported, or opTables. Within an op table each op of the tool's
// schema is in exactly one of ops, forbidden or unsupported. The registry
// test (registry_test.go) walks every builtin tool's schema and fails on a
// tool or op found in none of them, and on a table entry naming an op the
// tool no longer has.

import (
	"sort"
	"strings"
)

// kind is what a grant name does, beyond being allowed.
type kind uint8

const (
	// kindRead names a call that changes nothing, or only adds.
	kindRead kind = 0
	// kindRemoves names a call that removes or overwrites (A1 Q-C). Every
	// name is listed exactly in a grant anyway; the mark is what the
	// binding reports and what a reviewer reads a grant by.
	kindRemoves kind = 1 << iota
	// kindModel names a call that calls a model (§5.1): a grant naming it
	// needs a model_budget.
	kindModel
)

// opTable is one tool's grant names and the ops refused whatever a grant
// says.
type opTable struct {
	// names holds every grant name the tool takes: its plain ops, and the
	// qualified names (op:qualifier) an argument turns a call into.
	names map[string]kind
	// forbidden ops are refused app_op_forbidden (§6).
	forbidden map[string]bool
	// unsupported ops are refused app_tool_unsupported.
	unsupported map[string]bool
	// opless tools take no op: every call is the name "call".
	opless bool
}

func set(names ...string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

// LlmToolName is the synthetic tool a program's plain chat call is named by
// (A1 §6): the LLM gateway is no tool, so no dispatcher holds it, and the
// app path answers it itself.
const LlmToolName = "Llm"

// toolsForbidden are refused app_op_forbidden whatever a grant says (§6 and
// A1 §5): they start runs, author definitions, touch credentials, reach the
// network or the workspace itself, or ask a person in the agent's name.
var toolsForbidden = set(
	"Agent", "Evaluation", "Interruption", "Channel", "Workspace", "Surface",
	"HTTP", "WebFetch", "WebSearch", "Git", "Crypto", "Webhook",
	"CredentialDef", "A2AAgentDef", "A2AServerCardDef", "AgentDef",
	"DesignSystemDef", "DocumentSourceDef", "EgressRouteDef", "FontDef",
	"HookDef", "MCPServerDef", "MemoryBackendDef", "OutboundWebhookDef",
	"OperatorTokenDef", "ScheduleDef", "SkillDef", "TeamDef", "VolumeDef",
	"WebhookDef",
)

// toolsUnsupported are refused app_tool_unsupported until an amendment adds
// them (A1 §5). Any tool in none of the tables is too: an MCP tool, an A2A
// peer, a client tool, a localapi tool, or a builtin added after this list.
var toolsUnsupported = set("Write", "Edit", "NotebookEdit", "Skill", "History")

// opTables are the tools a program may be granted.
var opTables = map[string]opTable{
	"Read":     {opless: true, names: map[string]kind{"call": kindRead}},
	"Grep":     {opless: true, names: map[string]kind{"call": kindRead}},
	"Glob":     {opless: true, names: map[string]kind{"call": kindRead}},
	"Recall":   {opless: true, names: map[string]kind{"call": kindRead}},
	"Decision": {opless: true, names: map[string]kind{"call": kindModel}},
	// generate spends money or machine time at an engine; its own per-run caps
	// hold beside the grant's model_budget. animate calls no model. A copy (`to`)
	// never replaces a file.
	"Media": {names: map[string]kind{"generate": kindModel, "animate": kindRead, "profiles": kindRead}},
	// Calc's from references are checked against the grant where they are
	// read (PR2); a to reference writes, so a call with one needs call:to.
	"Calc": {opless: true, names: map[string]kind{"call": kindRead, "call:to": kindRemoves}},
	// Llm is not a tool; its one name is chat.
	LlmToolName: {opless: true, names: map[string]kind{"chat": kindModel}},
	"Identity": {names: map[string]kind{
		"profile": kindRead, "user": kindRead, "users": kindRead, "group": kindRead, "groups": kindRead,
		"can": kindRead, "explain": kindRead, "held": kindRead, "whoami": kindRead,
	}},
	"Context": {
		names: map[string]kind{"self": kindRead},
		// compact, wait and evict change or block the run (A1 §5).
		forbidden:   set("compact", "wait", "evict"),
		unsupported: set("tools", "guide", "doc", "permissions", "agents", "lineage", "evaluations", "channels", "help", "time", "state", "capabilities", "can", "reach", "context_items"),
	},
	"Path": {names: map[string]kind{
		"resolve": kindRead, "ls": kindRead, "stat": kindRead,
		"mkdir": kindRemoves, "mv": kindRemoves, "rm": kindRemoves,
	}},
	"File": {
		names: map[string]kind{
			"stat": kindRead, "ls": kindRead, "checkout": kindRead,
			"copy": kindRead, "keep": kindRead, "render": kindRead, "unpack": kindRead, "import": kindRead,
			// A plain extract runs with ocr never (A1 §2); extract:ocr may OCR.
			"extract": kindRead, "extract:ocr": kindModel, "extract:overwrite": kindRemoves,
			"transcribe": kindModel, "transcribe:overwrite": kindModel | kindRemoves,
			"copy:overwrite": kindRemoves, "keep:overwrite": kindRemoves, "render:overwrite": kindRemoves, "unpack:overwrite": kindRemoves,
			"import:reimport": kindRemoves, "import:path": kindRemoves,
			"rm": kindRemoves, "clear": kindRemoves, "commit": kindRemoves,
		},
		// The network goes through routes only (§6).
		forbidden: set("download", "upload"),
	},
	"Memory": {
		names: map[string]kind{
			"get": kindRead, "list": kindRead, "search": kindRead, "recall": kindRead, "placement": kindRead,
			"sql_query": kindRead,
			// add with infer runs the memory layer's model (A1 Q-B); with
			// infer false it stores the messages as one row.
			"add": kindRead, "add:infer": kindModel,
			"set": kindRemoves, "incr": kindRemoves, "merge": kindRemoves, "append_dedupe": kindRemoves,
			"bounded_list": kindRemoves, "supersede": kindRemoves, "restore": kindRemoves, "delete": kindRemoves,
			// sql_exec runs a write; define runs DDL through sql_exec (A1 §1).
			"sql_exec": kindRemoves, "define": kindRemoves,
		},
		// The consolidator's own grant (A1 §5).
		forbidden: set("cursor_get", "cursor_scan", "cursor_lease", "cursor_advance", "cursor_release", "pending_drain", "pending_ack"),
		// A transaction is keyed by run and scope (BuildTxnID), so a
		// program's would be its agent's own, and a sql_query inside an open
		// one is not read-only. Not offered in v1.
		unsupported: set("sql_begin", "sql_commit", "sql_rollback"),
	},
	"Document": {
		names: map[string]kind{
			// Reads.
			"get_document": kindRead, "documents_summary": kindRead, "query_documents": kindRead, "graph_snapshot": kindRead,
			"list_deleted": kindRead, "list_releases": kindRead, "get_release": kindRead, "release_snapshot": kindRead,
			"release_diff": kindRead, "get_chunk": kindRead, "lineage": kindRead, "graph_recall": kindRead,
			"list_facts": kindRead, "verbatim_answer": kindRead, "verification_stats": kindRead, "get_edges": kindRead,
			"get_edge": kindRead, "list_statements": kindRead, "get_annotation": kindRead, "annotation_inputs": kindRead,
			"list_annotations": kindRead, "describe_ontology": kindRead, "measure": kindRead, "effective_policy": kindRead,
			"memberships": kindRead, "place": kindRead, "extract_citations": kindRead, "query_chunks": kindRead,
			"list_tags": kindRead, "list_types": kindRead, "get_asset": kindRead, "export_md": kindRead,
			"export_canvas": kindRead, "history": kindRead, "get_version": kindRead, "diff": kindRead,
			"backlinks": kindRead, "search": kindRead, "related": kindRead, "unlinked_mentions": kindRead,
			"find_duplicates": kindRead, "resolve_anchor": kindRead,
			// Writes that only add.
			"create_document": kindRead, "create_chunk": kindRead, "remember": kindRead,
			"propose_statement": kindRead, "propose_entity": kindRead, "propose_subject": kindRead,
			"link_chunks": kindRead, "add_tags": kindRead,
			"import_canvas": kindRead, "import_md": kindRead, "lease": kindRead, "release": kindRead,
			"find_duplicates:propose": kindRead, "resolve_anchor:create_placeholder": kindRead,
			// Writes that remove or overwrite (A1 §3). upsert_chunk replaces
			// the chunk its natural_key names, set_annotation replaces the
			// annotation, define_type deletes and reinserts the type, and
			// create_document with a path re-points a name that may be held.
			"upsert_chunk": kindRemoves, "set_annotation": kindRemoves, "define_type": kindRemoves,
			"create_document:path": kindRemoves, "import_md:path": kindRemoves, "import_canvas:path": kindRemoves,
			"update_chunk": kindRemoves, "supersede_chunk": kindRemoves, "move_chunk": kindRemoves,
			"reorder_chunk": kindRemoves, "set_path": kindRemoves, "set_asset": kindRemoves,
			"import_md:reimport": kindRemoves, "unlink_chunks": kindRemoves, "remove_tags": kindRemoves,
			"delete_annotation": kindRemoves, "copy_documents": kindRemoves, "move_documents": kindRemoves,
			"move_documents:dangling": kindRemoves, "delete_document": kindRemoves, "delete_chunk": kindRemoves,
			// classify calls a model when a classifier is configured; a
			// program is held to the budget either way. Without write
			// report it also writes.
			"classify": kindModel, "classify:propose": kindModel | kindRemoves,
		},
		// Governance, rulings, federation and an operator's reads (§6, A1 §5).
		forbidden: set(
			"restore_document", "take_release", "delete_release", "mark_source", "import_scheme",
			"judge_fact", "accept_statement", "reject_statement", "judge_statements", "maintain_statement",
			"ontology_signals", "node_stats", "cluster", "cluster_edit", "accept_classification",
			"set_remote", "sync", "diff_remote", "list_bindings", "get_binding", "unbind",
			"list_conflicts", "resolve_conflict",
		),
	},
}

// documentReads is the Document ops that write nothing: the "Reads" of the
// Document table above (a test keeps the two in step).
var documentReads = set(
	"get_document", "documents_summary", "query_documents", "graph_snapshot",
	"list_deleted", "list_releases", "get_release", "release_snapshot",
	"release_diff", "get_chunk", "lineage", "graph_recall",
	"list_facts", "verbatim_answer", "verification_stats", "get_edges",
	"get_edge", "list_statements", "get_annotation", "annotation_inputs",
	"list_annotations", "describe_ontology", "measure", "effective_policy",
	"memberships", "place", "extract_citations", "query_chunks",
	"list_tags", "list_types", "get_asset", "export_md",
	"export_canvas", "history", "get_version", "diff",
	"backlinks", "search", "related", "unlinked_mentions",
	"find_duplicates", "resolve_anchor",
)

// documentProposals file a proposal for someone else to rule on and change no
// existing chunk or document.
var documentProposals = set("propose_statement", "propose_entity", "propose_subject")

// DocumentOpChangesContent reports whether a program's Document op can change
// or remove an existing chunk or document, so must not touch the tenant
// ontology's documents (A1 §5): every op but the reads and the proposals.
// An op this package does not know counts as one that changes content.
func DocumentOpChangesContent(op string) bool {
	return !documentReads[op] && !documentProposals[op]
}

// readNames are the grant names, per tool, of calls that write nothing: no
// row, file, name or document is added, changed or removed (the tables'
// kindRead also covers calls that only add). A model call writes nothing
// here either; its spend is counted in the usage ledger. A name not listed,
// in a tool not listed, writes.
var readNames = map[string]map[string]bool{
	"Read": set("call"), "Grep": set("call"), "Glob": set("call"), "Recall": set("call"),
	"Calc": set("call"), "Decision": set("call"), LlmToolName: set("chat"),
	"Identity": set("profile", "user", "users", "group", "groups", "can", "explain", "held", "whoami"),
	"Context":  set("self"),
	"Path":     set("resolve", "ls", "stat"),
	"Media":    set("profiles"),
	"File":     set("stat", "ls"),
	"Memory":   set("get", "list", "search", "recall", "placement", "sql_query"),
	"Document": documentReads,
}

// WritesNothing reports whether a call needing names of tool writes nothing,
// so its record need not go to the audit stream (RFC IO §4.6). It answers
// false for a name or tool this package does not know, and for no names: a
// call is taken to write unless every name it needs is a read.
func WritesNothing(tool string, names []string) bool {
	reads := readNames[tool]
	if len(names) == 0 || reads == nil {
		return false
	}
	for _, n := range names {
		if !reads[n] {
			return false
		}
	}
	return true
}

// GrantableOps is every op of tool a grant may name, without the ":" variants
// (a census walks it, so a new op cannot go unlisted); nil for a tool the
// tables do not know.
func GrantableOps(tool string) []string {
	t, ok := opTables[tool]
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for name := range t.names {
		op, _, _ := strings.Cut(name, ":")
		if !seen[op] {
			seen[op] = true
			out = append(out, op)
		}
	}
	sort.Strings(out)
	return out
}
