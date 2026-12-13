package builtin

import (
	"context"
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// toolmode_delete.go — which calls of the Document and Memory tools delete
// stored data, for an agent granted the tool in no_delete mode (tool_modes,
// WP-5 part A, ruling R5(b)). The dispatcher refuses those calls before the
// tool runs; every other call, writes and overwrites included, runs.
//
// Deleting is what cannot be undone. An overwrite through update_chunk keeps
// its revision history; a Memory set overwrites with no prior value, which is
// left to recoverable deletes (WP-5 part B). SQL DML (DELETE, UPDATE) is not
// refused: the ruling names the DDL that removes tables or columns.

// documentDeleteOps are the Document ops that delete in every case. An op not
// named here deletes only when deletesFor says so for the call.
var documentDeleteOps = map[string]bool{
	"delete_document": true,
	"delete_chunk":    true,
	// Not a delete, but refused with them (RFC HW Q1): a run held to no_delete
	// may not undo an owner's delete either, whatever its restore_scopes say.
	"restore_document": true,
	// A release is the record a consumer asked to keep (RFC IB): removing it is a
	// delete, whatever release_scopes say.
	"delete_release": true,
	// Ending a binding (RFC IC) removes its row and its base; the remote is never
	// touched, but what the binding recorded is gone.
	"unbind": true,
}

// documentInputDeletes classifies a decoded Document call. An op the tool does
// not offer is not shown to keep the data, so it deletes.
func documentInputDeletes(in docInput) bool {
	if _, known := documentOpModes[in.Op]; !known {
		return true
	}
	if documentDeleteOps[in.Op] {
		return true
	}
	// move_documents with dangling: drop deletes the relations that would
	// cross scopes; refuse (the default) refuses the move instead.
	return in.Op == "move_documents" && in.Dangling == "drop"
}

// CallDeletes implements tools.DeleteClassifier for the Document tool, on
// Execute's decode.
func (d *Document) CallDeletes(raw json.RawMessage) (string, bool, error) {
	var in docInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", true, err
	}
	return in.Op, documentInputDeletes(in), nil
}

// memoryDeleteOps are the Memory ops that delete in every case; sql_exec
// deletes when its statement does (sqlmem.RemovesData).
var memoryDeleteOps = map[string]bool{
	"delete": true,
	// Not a delete, but refused with them (RFC HW §3.3), as restore_document
	// is for Document: a run held to no_delete may not undo an owner's
	// overwrite or delete either, whatever its restore_scopes say.
	"restore": true,
}

// memoryInputDeletes classifies a decoded Memory call. An op the tool does
// not offer is not shown to keep the data, so it deletes.
func memoryInputDeletes(in memoryInput) bool {
	if !memoryOffersOp(in.Op) {
		return true
	}
	if memoryDeleteOps[in.Op] {
		return true
	}
	return in.Op == "sql_exec" && sqlmem.RemovesData(in.Statement)
}

// memoryOpNames is the op enum of the Memory tool's own schema, read once, so
// the set a call is judged against is the one the model is shown. A schema
// that does not parse yields no ops, and every call then counts as a delete.
var memoryOpNames = func() map[string]bool {
	var s struct {
		Properties struct {
			Op struct {
				Enum []string `json:"enum"`
			} `json:"op"`
		} `json:"properties"`
	}
	ops := map[string]bool{}
	if json.Unmarshal([]byte(memoryInputSchema), &s) == nil {
		for _, op := range s.Properties.Op.Enum {
			ops[op] = true
		}
	}
	return ops
}()

// memoryOffersOp reports whether op is one of the Memory tool's ops.
func memoryOffersOp(op string) bool { return memoryOpNames[op] }

// CallDeletes implements tools.DeleteClassifier for the Memory tool, on
// Execute's decode.
func (m *Memory) CallDeletes(raw json.RawMessage) (string, bool, error) {
	var in memoryInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", true, err
	}
	return in.Op, memoryInputDeletes(in), nil
}

// memoryModeRefusal is the Memory tool's own no_delete check, for a call that
// does not come through the run's dispatcher (another tool calling it
// in-process on the run's ctx), as documentModeRefusal is for Document.
func memoryModeRefusal(ctx context.Context, in memoryInput) *tools.Result {
	mode := tools.PolicyOf(ctx).ToolModes["Memory"]
	if mode == "" || (mode == config.ToolModeNoDelete && !memoryInputDeletes(in)) {
		return nil
	}
	r := tools.ToolModeRefusal("Memory", mode, in.Op)
	return &r
}

var (
	_ tools.DeleteClassifier = (*Document)(nil)
	_ tools.DeleteClassifier = (*Memory)(nil)
)
