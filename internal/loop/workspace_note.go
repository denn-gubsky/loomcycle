package loop

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// WorkspaceNoteLine is the runtime's line telling the model a workspace of
// its run was lost (ready false) or is ready again. The name is the only
// text in it the run chose, and the caller passes only a name the workspace
// lifecycle accepts (letters, digits, '.', '-', '_').
func WorkspaceNoteLine(name string, ready bool) string {
	if ready {
		return fmt.Sprintf("Workspace %s is ready again.", name)
	}
	return fmt.Sprintf("Workspace %s was lost: its worker went away, and its commands and surface fail until it is ready again.", name)
}

// WorkspaceNoteTurn is the user turn a workspace note becomes, live and on
// replay: one text block, the runtime's trusted words (as a children note).
func WorkspaceNoteTurn(note string) providers.Message {
	return providers.Message{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: note}}}
}

// appendWorkspaceNote appends the runtime's note about the run's workspaces,
// when WorkspaceNote has one, as its own user turn before the model call.
func (o *RunOptions) appendWorkspaceNote(ctx context.Context, messages []providers.Message) []providers.Message {
	if o.WorkspaceNote == nil {
		return messages
	}
	note := o.WorkspaceNote(ctx)
	if note == "" {
		return messages
	}
	return append(messages, WorkspaceNoteTurn(note))
}
