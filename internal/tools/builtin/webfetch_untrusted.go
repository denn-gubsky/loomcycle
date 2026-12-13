package builtin

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// UntrustedResult implements tools.UntrustedResultTool: every successful
// WebFetch call returns a fetched page, which the model reads as data, not
// instructions (R6 scope (ii); see document_untrusted.go).
func (f *WebFetch) UntrustedResult(json.RawMessage) (string, bool) {
	return "WebFetch", true
}

var _ tools.UntrustedResultTool = (*WebFetch)(nil)
