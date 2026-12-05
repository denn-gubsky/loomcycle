package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// rowWorkspaceNote records the note a run's model call carried about its
// workspaces lost or ready again, replayed as the same user turn. Store-only:
// the live stream and a re-attach show the workspace_lost and
// workspace_ready events instead.
const rowWorkspaceNote = "workspace_note"

// workspaceNoteRow is a workspace_note row: the note as the model read it,
// and the seq of the last workspace_lost or workspace_ready event it covers,
// so a resumed run starts after it.
type workspaceNoteRow struct {
	Note    string `json:"note"`
	Through int64  `json:"through"`
}

// workspaceStateTypes are the events a workspace note is made from.
var workspaceStateTypes = []string{string(providers.EventWorkspaceLost), string(providers.EventWorkspaceReady)}

// workspaceNoteReadLimit bounds one page of the read of a run's events since
// its last note.
const workspaceNoteReadLimit = 500

// workspaceNoteStore is what a run's workspace notes need of the store.
type workspaceNoteStore interface {
	AppendEvent(ctx context.Context, runID, eventType string, payload []byte) error
	GetRunEventsSince(ctx context.Context, runID string, afterSeq int64, limit int) ([]store.Event, error)
	GetLastEventOfTypes(ctx context.Context, runID string, types []string) (store.Event, error)
}

// workspaceNoter makes a run's notes about its workspaces from the
// workspace_lost and workspace_ready events on its transcript. Those are
// appended by whichever replica marked the workspace (a sweep, a worker's
// attach), so reading them from the store tells a run on any replica, and a
// resumed one, the same.
type workspaceNoter struct {
	events workspaceNoteStore
	runID  string
	mu     sync.Mutex
	// cursor is the seq of the last workspace event a note covered; loaded
	// lazily from the run's last workspace_note row.
	cursor int64
	loaded bool
}

// workspaceNoteFor returns the loop's WorkspaceNote for run runID, nil when
// the runtime has no workspaces (no run can own one).
func (s *Server) workspaceNoteFor(runID string) func(context.Context) string {
	if s.workspaces == nil || s.store == nil || runID == "" {
		return nil
	}
	n := &workspaceNoter{events: s.store, runID: runID}
	return n.take
}

// take returns the note for what changed since the last one, recorded as a
// workspace_note row first, or "" when nothing did. A store fault returns ""
// and the note comes with a later call: one indexed read per model call
// when nothing changed.
func (n *workspaceNoter) take(ctx context.Context) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.loaded {
		last, err := n.events.GetLastEventOfTypes(ctx, n.runID, []string{rowWorkspaceNote})
		var nf *store.ErrNotFound
		switch {
		case err == nil:
			var row workspaceNoteRow
			if json.Unmarshal(last.Payload, &row) == nil {
				n.cursor = row.Through
			}
		case !errors.As(err, &nf):
			return ""
		}
		n.loaded = true
	}
	last, err := n.events.GetLastEventOfTypes(ctx, n.runID, workspaceStateTypes)
	if err != nil || last.Seq <= n.cursor {
		return ""
	}
	var changes []workspaceChange
	after := n.cursor
	for {
		evs, err := n.events.GetRunEventsSince(ctx, n.runID, after, workspaceNoteReadLimit)
		if err != nil {
			return ""
		}
		for _, ev := range evs {
			after = ev.Seq
			if c, ok := workspaceChangeOf(ev); ok {
				changes = append(changes, c)
			}
		}
		if len(evs) < workspaceNoteReadLimit || after >= last.Seq {
			break
		}
	}
	through := max(after, last.Seq)
	note := workspaceNote(changes)
	if note == "" {
		n.cursor = through
		return ""
	}
	payload, err := json.Marshal(workspaceNoteRow{Note: note, Through: through})
	if err != nil {
		return ""
	}
	// The row first: a note the transcript does not hold would be in the
	// conversation and missing on a resume. Unrecorded, it comes again.
	if err := n.events.AppendEvent(context.WithoutCancel(ctx), n.runID, rowWorkspaceNote, payload); err != nil {
		slog.WarnContext(ctx, "workspace note: cannot record it; the run is told with a later call", "run_id", n.runID, "err", err)
		return ""
	}
	n.cursor = through
	return note
}

// workspaceChange is one workspace_lost or workspace_ready event.
type workspaceChange struct {
	name  string
	ready bool
}

func workspaceChangeOf(ev store.Event) (workspaceChange, bool) {
	var ready bool
	switch ev.Type {
	case string(providers.EventWorkspaceLost):
	case string(providers.EventWorkspaceReady):
		ready = true
	default:
		return workspaceChange{}, false
	}
	var pe providers.Event
	if json.Unmarshal(ev.Payload, &pe) != nil || pe.WorkspaceState == nil {
		return workspaceChange{}, false
	}
	return workspaceChange{name: pe.WorkspaceState.Workspace, ready: ready}, true
}

// workspaceNote is the note for changes, oldest first: one line per
// workspace, in the order each first changed, saying its LATEST state. A
// workspace lost and ready again before the model's next call reads only as
// ready again: the model acts on what holds now, and any op that failed
// meanwhile already told it so. A name the lifecycle would not accept is
// left out, so no other text the run wrote reaches the line.
func workspaceNote(changes []workspaceChange) string {
	var order []string
	latest := map[string]bool{}
	for _, c := range changes {
		if !lifecycle.ValidName(c.name) {
			continue
		}
		if _, seen := latest[c.name]; !seen {
			order = append(order, c.name)
		}
		latest[c.name] = c.ready
	}
	lines := make([]string, 0, len(order))
	for _, name := range order {
		lines = append(lines, loop.WorkspaceNoteLine(name, latest[name]))
	}
	return strings.Join(lines, "\n")
}

// workspaceNoteOf is a workspace_note row's note, "" when it is malformed.
func workspaceNoteOf(payload []byte) string {
	var row workspaceNoteRow
	if json.Unmarshal(payload, &row) != nil {
		return ""
	}
	return row.Note
}
