package loop

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A workspace note is asked for before every model call and, when there is
// one, reaches the model once as a turn of its own: in the call it arrived
// before, and in later calls only as that same turn of the history, never
// appended again.
func TestRun_WorkspaceNote_IsInjectedOnce(t *testing.T) {
	note := WorkspaceNoteLine("game", false)
	asked := 0
	// inject set makes the first call a tool round, so the run makes a
	// second call; nothing reads the channel.
	prov := &steerProvider{inject: make(chan steer.Message, 1)}
	_, err := Run(context.Background(), RunOptions{
		Provider: prov, Model: "x",
		Tools:      []tools.Tool{noopTool{}},
		Dispatcher: tools.NewDispatcher([]tools.Tool{noopTool{}}),
		Segments:   steerSegs(),
		WorkspaceNote: func(context.Context) string {
			asked++
			if asked == 1 {
				return note
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(prov.requests) < 2 {
		t.Fatalf("%d model calls, want at least 2", len(prov.requests))
	}
	if asked != len(prov.requests) {
		t.Errorf("asked for a note %d times over %d model calls; want once per call", asked, len(prov.requests))
	}
	for i, req := range prov.requests {
		if n := turnsWith(req, note); n != 1 {
			t.Errorf("request %d holds the note in %d turns, want 1", i, n)
		}
	}
	if !strings.Contains(note, "Workspace game was lost") {
		t.Errorf("the line = %q", note)
	}
}

// turnsWith counts the user turns whose text holds needle.
func turnsWith(msgs []providers.Message, needle string) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" && userTurnWith([]providers.Message{m}, needle) != "" {
			n++
		}
	}
	return n
}
