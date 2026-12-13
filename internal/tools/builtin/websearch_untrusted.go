package builtin

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// UntrustedResult implements tools.UntrustedResultTool: every successful
// WebSearch call returns search results from the web, which the model reads as data, not
// instructions (R6 scope (ii); see document_untrusted.go).
func (s *WebSearch) UntrustedResult(json.RawMessage) (string, bool) {
	return "WebSearch", true
}

var _ tools.UntrustedResultTool = (*WebSearch)(nil)
