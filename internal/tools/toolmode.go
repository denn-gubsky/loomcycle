package tools

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// ModalTool is a tool whose every operation is classified as a read or a
// write, so an agent definition can grant it in read mode (tool_modes, RFC
// GL D6). The classification belongs to the tool, next to its op list; the
// dispatcher only asks.
type ModalTool interface {
	// CallIsRead reports the operation input names and whether the call only
	// reads. A call it cannot classify — an unknown op, an input it cannot
	// decode — is not a read: the dispatcher then refuses it in read mode.
	// decodeErr is set when the input does not decode as the tool's Execute
	// decodes it; the refusal then names the decode error, which the tool
	// would have given itself, rather than a missing op.
	CallIsRead(input json.RawMessage) (op string, read bool, decodeErr error)
}

// DeleteClassifier is a tool that says which of its calls delete stored data,
// so an agent definition can grant it in no_delete mode (tool_modes, WP-5
// part A). As with ModalTool, the classification belongs to the tool.
type DeleteClassifier interface {
	// CallDeletes reports the operation input names and whether the call may
	// delete stored data. A call it cannot classify — an unknown op, an input
	// it cannot decode — deletes: the dispatcher then refuses it in no_delete
	// mode. decodeErr is as for ModalTool.CallIsRead.
	CallDeletes(input json.RawMessage) (op string, deletes bool, decodeErr error)
}

// SetToolModes narrows tools this dispatcher holds to some of their
// operations: modes maps a tool name to its mode (config.AgentDef.ToolModes).
// Set once, when a run's dispatcher is built from its definition, so every
// call through it is held to the modes, whoever makes it.
func (d *Dispatcher) SetToolModes(modes map[string]string) {
	if len(modes) == 0 {
		d.modes = nil
		return
	}
	d.modes = maps.Clone(modes)
}

// refuseToolMode refuses a call the tool's mode does not allow, before the
// tool runs, so nothing is changed. It fails closed: a tool with a mode that
// cannot classify the call (not a ModalTool for read, not a DeleteClassifier
// for no_delete, or not this dispatcher's), or an unknown mode, refuses the
// call.
func (d *Dispatcher) refuseToolMode(name string, input json.RawMessage) (Result, bool) {
	mode, ok := d.modes[name]
	if !ok {
		return Result{}, false
	}
	op, allowed := "", false
	var decodeErr error
	switch mode {
	case config.ToolModeRead:
		if m, isModal := d.tools[name].(ModalTool); isModal {
			op, allowed, decodeErr = m.CallIsRead(input)
		}
	case config.ToolModeNoDelete:
		if m, classifies := d.tools[name].(DeleteClassifier); classifies {
			var deletes bool
			op, deletes, decodeErr = m.CallDeletes(input)
			allowed = !deletes
		}
	}
	if decodeErr != nil {
		return InputDecodeRefusal(name, decodeErr), true
	}
	if allowed {
		return Result{}, false
	}
	return ToolModeRefusal(name, mode, op), true
}

// ToolModeRefusal is the refusal of a call a tool's mode does not allow. The
// dispatcher and the modal tools themselves (for a call another tool makes
// in-process) give the same one.
func ToolModeRefusal(name, mode, op string) Result {
	what := "op " + op
	if op == "" {
		what = "a call with no recognised op"
	}
	if mode == config.ToolModeNoDelete {
		msg := fmt.Sprintf("%s refused: this agent holds the %s tool in no_delete mode, which refuses the operations that delete stored data, and %s is one. Nothing was changed.",
			name, name, what)
		if op == "" {
			msg = fmt.Sprintf("%s refused: this agent holds the %s tool in no_delete mode, and %s cannot be shown to keep stored data. Nothing was changed.",
				name, name, what)
		}
		return Result{
			Text:    msg,
			IsError: true,
			Error: &ErrorInfo{Category: CategoryPermission, Retryable: false,
				Description: "Leave the data in place (overwrite or mark it instead), or ask the owner to delete it."},
		}
	}
	msg := fmt.Sprintf("%s refused: this agent holds the %s tool in %s mode, which allows only its read operations, and %s is not one. Nothing was changed.",
		name, name, mode, what)
	return Result{
		Text:    msg,
		IsError: true,
		Error: &ErrorInfo{Category: CategoryPermission, Retryable: false,
			Description: "Use a read operation of " + name + " instead, or ask an operator for an agent that may write."},
	}
}

// InputDecodeRefusal is the refusal of a call whose input does not decode.
// It is the error the tool itself gives for such an input (a validation
// error naming the decode failure), so a model in read mode learns what is
// wrong with its call instead of being told it asked for a write. Nothing ran:
// the call is refused before dispatch, as any read-mode refusal is.
func InputDecodeRefusal(name string, decodeErr error) Result {
	return Result{
		Text:    name + ": invalid input JSON: " + decodeErr.Error() + ". Nothing was run.",
		IsError: true,
		Error: &ErrorInfo{Category: CategoryValidation, Retryable: false,
			Description: "Resend the call as one JSON object matching the " + name + " input schema."},
	}
}

// NarrowToolModes is a spawned child's tool modes: its own definition's, with
// every mode its parent run holds added, the stricter one winning (read over
// no_delete, config.StricterToolMode). A mode is sticky down the spawn tree,
// so a read-mode run cannot write, and a no_delete run cannot delete, through
// a child whose own definition holds the tool whole. A parent mode on a tool
// the child does not hold is kept too: it narrows nothing there, and keeping
// it needs no knowledge of the child's tools.
func NarrowToolModes(parent, child map[string]string) map[string]string {
	if len(parent) == 0 {
		return child
	}
	out := maps.Clone(child)
	if out == nil {
		out = make(map[string]string, len(parent))
	}
	for tool, mode := range parent {
		out[tool] = config.StricterToolMode(out[tool], mode)
	}
	return out
}
