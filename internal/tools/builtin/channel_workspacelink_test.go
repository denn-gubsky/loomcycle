package builtin

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// A workspace channel's max_bytes defaults to, and is bounded by, the limit
// every surface puts on a channel message (RFC HL §2). The two constants
// live in packages that do not import each other; this keeps them equal.
func TestChannelMaxValueBytes_IsTheWorkspaceLinkBound(t *testing.T) {
	if ChannelMaxValueBytes != workspacelink.MaxMessageBytes {
		t.Fatalf("ChannelMaxValueBytes = %d, workspacelink.MaxMessageBytes = %d", ChannelMaxValueBytes, workspacelink.MaxMessageBytes)
	}
}
