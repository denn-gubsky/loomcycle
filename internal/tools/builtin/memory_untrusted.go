package builtin

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// memory_untrusted.go — which Memory ops return stored content the model must
// read as data, not instructions (F-7; see document_untrusted.go). A value,
// a note, a fact or a SQL row may have been written by an earlier run that a
// fetched page steered.
//
// The rule: an op that returns what is stored is fenced, including the
// reducer writes (merge, append_dedupe, bounded_list), which answer with the
// whole stored value after the write, earlier writers' content included. An
// op that returns only its own effect (an ack, a counter, a lease) is not.

var (
	memStored   = untrustedOp{fenced: true, why: "returns stored values, notes, facts or rows a run may have written"}
	memAfter    = untrustedOp{fenced: true, why: "a write that answers with the whole stored value, earlier writers' content included"}
	memEffect   = untrustedOp{why: "returns only the call's own effect (an ack, an id, a counter or a lease), no stored text"}
	memSQLWrite = untrustedOp{why: "a SQL write: returns rows affected, not stored rows"}
)

var memoryUntrustedOps = map[string]untrustedOp{
	"get":            memStored,
	"set":            memEffect,
	"delete":         memEffect,
	"list":           memStored,
	"incr":           memEffect,
	"search":         memStored,
	"merge":          memAfter,
	"append_dedupe":  memAfter,
	"bounded_list":   memAfter,
	"restore":        memAfter,
	"add":            memEffect,
	"recall":         memStored,
	"placement":      {fenced: true, why: "returns ontology terms and subjects of the tenant, which runs may write"},
	"sql_query":      memStored,
	"sql_exec":       memSQLWrite,
	"sql_begin":      memEffect,
	"sql_commit":     memEffect,
	"sql_rollback":   memEffect,
	"cursor_get":     {why: "returns the consolidation watermark and lease only"},
	"cursor_scan":    {fenced: true, why: "returns the settled chats awaiting consolidation, titles included"},
	"cursor_lease":   memEffect,
	"cursor_advance": memEffect,
	"cursor_release": memEffect,
	"supersede":      memEffect,
	"pending_drain":  {fenced: true, why: "returns queued memories with the text runs added"},
	"pending_ack":    memEffect,
}

// UntrustedResult implements tools.UntrustedResultTool.
func (m *Memory) UntrustedResult(raw json.RawMessage) (string, bool) {
	return opUntrusted("Memory", memoryUntrustedOps, raw)
}

var _ tools.UntrustedResultTool = (*Memory)(nil)
