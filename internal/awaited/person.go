package awaited

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// What a run in a team walk needs a person for, as `needs_person` says it.
const (
	// PersonPause: the walk itself is paused, at a breakpoint or a used-up
	// limit. Answered through the walk's interrupt.
	PersonPause = "pause"
	// PersonQuestion: a run asked a person. Answered through its interrupt.
	PersonQuestion = "question"
	// PersonInput: a run is parked for a message. Answered with a run input.
	PersonInput = "input"
	// PersonReview: an answer is held for a verdict. Answered with a review.
	PersonReview = "review"
)

const (
	// PersonWaitsMax is how many waits one walk names; Count has them all.
	PersonWaitsMax = 20
	// personScanCap bounds the running runs one read judges, over all the walks
	// it was asked about, each with two small queries.
	personScanCap = 500
)

// PersonNeeded is what a team walk waits for a person on. Nil when nobody is
// needed.
type PersonNeeded struct {
	Count int          `json:"count"`
	Waits []PersonWait `json:"waits,omitempty"` // oldest run first, at most PersonWaitsMax
	// Partial: not every running run was looked at, so there may be more waits
	// than Count. With a Count of 0 it means "not known", never "nobody".
	Partial bool `json:"partial,omitempty"`
}

// PersonWait is one of them: which run, and why.
type PersonWait struct {
	Kind  string `json:"kind"`
	RunID string `json:"run_id"`
	// State is the walk's state the wait is in.
	State string `json:"state,omitempty"`
	// Agent is the agent that waits; empty on a pause, which is the walk's own.
	Agent string `json:"agent,omitempty"`
	// InterruptID is the question to answer, on a pause and a question.
	InterruptID string `json:"interrupt_id,omitempty"`
	// PauseType is why the walk paused, on a pause.
	PauseType string `json:"pause_type,omitempty"`
	// ExpiresAt (RFC 3339, UTC) is when the wait ends by itself; empty = it
	// does not.
	ExpiresAt string `json:"expires_at,omitempty"`
}

// PersonReader is the slice of store.Store PersonNeededBy reads.
type PersonReader interface {
	EventReader
	ListRunningRunsOfWalks(ctx context.Context, walkIDs []string, limit int) ([]store.Run, bool, error)
	InterruptListByRun(ctx context.Context, runID, statusFilter string) ([]store.InterruptRow, error)
}

// PersonNeededBy says, for each of the given walks' own runs, which runs in it
// wait for a person now. A walk nobody is needed for is absent; so is any run
// that is not a running walk.
//
// It is derived from the running runs at the read, not stored, so it cannot go
// stale: a walk whose server died has no running run. Waiting for a channel or
// for child runs is not waiting for a person.
//
// A walk started inside another is a run of the outer one: its own pause shows
// on both, and the waits of its members on its own row only.
func PersonNeededBy(ctx context.Context, st PersonReader, walks ...store.Run) map[string]*PersonNeeded {
	out := map[string]*PersonNeeded{}
	var ids []string
	for _, w := range walks {
		if w.Status == store.RunRunning && store.WalkTeam(w.AgentID) != "" {
			ids = append(ids, w.ID)
		}
	}
	if len(ids) == 0 {
		return out
	}
	of := func(walkID string) *PersonNeeded {
		if out[walkID] == nil {
			out[walkID] = &PersonNeeded{}
		}
		return out[walkID]
	}
	partial := func(walkIDs ...string) {
		for _, id := range walkIDs {
			of(id).Partial = true
		}
	}
	runs, more, err := st.ListRunningRunsOfWalks(ctx, ids, personScanCap)
	if err != nil {
		slog.WarnContext(ctx, "needs_person: reading the walks' running runs failed", "err", err)
		partial(ids...)
		return out
	}
	if more {
		partial(ids...)
	}
	for _, r := range runs {
		// The walk the run is in, and the walk it is.
		var in []string
		if slices.Contains(ids, r.ID) {
			in = append(in, r.ID)
		}
		if pc := r.ParentContext; pc != nil && slices.Contains(ids, pc.WalkID) {
			in = append(in, pc.WalkID)
		}
		waits, err := personWaitsOf(ctx, st, r)
		if err != nil {
			slog.WarnContext(ctx, "needs_person: reading a run's waits failed", "run_id", r.ID, "err", err)
			partial(in...)
		}
		for _, id := range in {
			for _, w := range waits {
				n := of(id)
				if n.Count++; len(n.Waits) < PersonWaitsMax {
					n.Waits = append(n.Waits, w)
				}
			}
		}
	}
	return out
}

// personWaitsOf is what one running run waits for a person on: every question
// it has pending, and its park or its hold.
//
// Not ForRun: that names the newest open call only, so a question asked beside
// a channel read would be missed.
func personWaitsOf(ctx context.Context, st PersonReader, r store.Run) ([]PersonWait, error) {
	base := PersonWait{RunID: r.ID}
	if store.WalkTeam(r.AgentID) == "" {
		base.Agent = r.Agent
	}
	if r.ParentContext != nil {
		base.State = r.ParentContext.State
	}
	asks, err := st.InterruptListByRun(ctx, r.ID, store.InterruptStatusPending)
	if err != nil {
		return nil, err
	}
	var out []PersonWait
	for _, a := range slices.Backward(asks) { // listed newest first
		w := base
		w.Kind, w.InterruptID = PersonQuestion, a.InterruptID
		if a.WalkPause != nil {
			w.Kind, w.State, w.PauseType = PersonPause, a.WalkPause.State, a.WalkPause.Type
		}
		if !a.ExpiresAt.IsZero() {
			w.ExpiresAt = a.ExpiresAt.UTC().Format(time.RFC3339)
		}
		out = append(out, w)
	}
	last, err := st.GetLastEventOfTypes(ctx, r.ID, HoldEndingEvents)
	if err != nil {
		if errors.As(err, new(*store.ErrNotFound)) {
			return out, nil
		}
		return out, err
	}
	w := base
	var p providers.Event
	_ = json.Unmarshal(last.Payload, &p) // the type alone says it waits
	switch last.Type {
	case string(providers.EventAwaitingInput):
		w.Kind = PersonInput
		if p.AwaitingInput != nil {
			w.ExpiresAt = p.AwaitingInput.ExpiresAt
		}
	case string(providers.EventAwaitingReview):
		w.Kind = PersonReview
		if p.AwaitingReview != nil {
			w.ExpiresAt = p.AwaitingReview.ExpiresAt
		}
	default:
		return out, nil
	}
	return append(out, w), nil
}
