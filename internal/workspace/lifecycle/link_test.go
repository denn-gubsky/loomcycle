package lifecycle

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// An op is sent linked only when it starts a process in a workspace that
// declares channels (RFC HL plan B8): a file op, or any op of a workspace
// without a declaration, is not.
func TestLinkedOp_OnlyAProcessOfADeclaringWorkspace(t *testing.T) {
	decl := store.WorkspaceChannels{"done": {From: store.WorkspaceChannelFromApp}}
	empty := store.WorkspaceChannels{}
	linked := store.WorkspaceRow{Channels: &decl}
	for _, c := range []struct {
		row  store.WorkspaceRow
		op   string
		want bool
	}{
		{linked, workspace.OpExec, true},
		{linked, workspace.OpServerStart, true},
		{linked, workspace.OpRunCell, true},
		{linked, workspace.OpRead, false},
		{linked, workspace.OpServerLogs, false},
		{linked, workspace.OpResetKernel, false},
		{store.WorkspaceRow{}, workspace.OpExec, false},
		{store.WorkspaceRow{Channels: &empty}, workspace.OpServerStart, false},
	} {
		if got := linkedOp(c.row, c.op); got != c.want {
			t.Errorf("%s with channels %v: linked %v, want %v", c.op, c.row.Channels, got, c.want)
		}
	}
}
