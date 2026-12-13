package builtin

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// path_untrusted.go — which Path ops return stored content the model must
// read as data, not instructions (F-7; see document_untrusted.go). Entry
// names and the folder summaries ls returns with with_summary are written by
// runs.

var pathUntrustedOps = map[string]untrustedOp{
	"resolve": {fenced: true, why: "returns the stored entry a path names"},
	"ls":      {fenced: true, why: "returns stored entry names, and with with_summary their annotations"},
	"stat":    {fenced: true, why: "returns a stored entry's name and metadata"},
	"mkdir":   {why: "a write: returns the entry it made"},
	"mv":      {why: "a write: returns the paths it moved"},
	"rm":      {why: "a write: returns what it removed"},
}

// UntrustedResult implements tools.UntrustedResultTool.
func (p *Path) UntrustedResult(raw json.RawMessage) (string, bool) {
	return opUntrusted("Path", pathUntrustedOps, raw)
}

var _ tools.UntrustedResultTool = (*Path)(nil)
