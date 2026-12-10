package builtin

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// UntrustedResult implements tools.UntrustedResultTool: every successful
// HTTP call returns a response from a remote host, which the model reads as data, not
// instructions (R6 scope (ii); see document_untrusted.go).
func (h *HTTP) UntrustedResult(json.RawMessage) (string, bool) {
	return "HTTP", true
}

var _ tools.UntrustedResultTool = (*HTTP)(nil)
