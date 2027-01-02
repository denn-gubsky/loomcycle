package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/teamspec"
)

// RFC JR: walk groups — a shared limit on how many team walks run at once,
// with a first-come queue for the rest.

// WalkGroupRunningMax bounds a group's number.
const WalkGroupRunningMax = 1000

// WalkGroupRow is one group of a tenant: at most MaxRunning walks of the teams
// that name it run at once.
type WalkGroupRow struct {
	TenantID   string
	Name       string
	MaxRunning int
	UpdatedAt  time.Time
	UpdatedBy  string
}

// WalkGroupUse is a group with how many of its walks run and wait now.
type WalkGroupUse struct {
	WalkGroupRow
	Running int
	Queued  int
}

// Validate says what is wrong with a group; nil for none.
func (g WalkGroupRow) Validate() error {
	if err := teamspec.ValidateWalkGroupName(g.Name); err != nil {
		return err
	}
	if g.MaxRunning < 1 || g.MaxRunning > WalkGroupRunningMax {
		return fmt.Errorf("max_running must be from 1 to %d", WalkGroupRunningMax)
	}
	return nil
}

// ErrWalkGroupInUse refuses to delete a group while walks of it run or wait.
var ErrWalkGroupInUse = errors.New("walks of this group are running or waiting")

// ErrWalkLimit is a walk that may not start now: its group runs as many as it
// may, or others wait before it.
var ErrWalkLimit = errors.New("the walk group is at its limit")

// WalkQueueFullError refuses a walk because its group's queue is full.
type WalkQueueFullError struct {
	Capacity int
	Queued   int
}

func (e *WalkQueueFullError) Error() string {
	return fmt.Sprintf("the walk group's queue is full (%d waiting, %d allowed)", e.Queued, e.Capacity)
}

// WalkPlaceRequest asks for a place in a group for a walk about to be created.
// The tenant is the run identity's.
type WalkPlaceRequest struct {
	Group string
	// MaxQueued is how many walks of the group may wait; 0 = none.
	MaxQueued int
	// StartNow starts the walk whatever the limit, and counts it: a walk whose
	// caller is itself a walk holding a place would otherwise wait for a place
	// its caller never gives back.
	StartNow bool
	// Reject refuses with ErrWalkLimit instead of queueing.
	Reject bool
	// Waited marks a queued walk one process waits for; it cannot be started
	// by another and is lost with that process. Otherwise Input is what any
	// replica starts it from.
	Waited bool
	Input  json.RawMessage
	// ChunkScope and ChunkID are the board chunk the walk works on; at most one
	// walk of a group works on a chunk. Within a scope that is a user's own,
	// only the same user's walks are compared.
	ChunkScope string
	ChunkID    string
	// Ancestors are the runs the walk is started from inside of: one of them
	// may hold the chunk.
	Ancestors []string
}

// WalkPlaced is the answer to a WalkPlaceRequest.
type WalkPlaced struct {
	// Run is the created row: running, or queued at Position (1 = next).
	Run      Run
	Position int
	// Holder, when set, is the run id of the walk already on the chunk, and
	// nothing was created.
	Holder string
}

// WalkPlace is a walk's place in its group.
type WalkPlace struct {
	RunID      string
	TenantID   string
	Group      string
	ChunkScope string
	ChunkID    string
	Waited     bool
}

// WalkGroupStore keeps walk groups and the places their walks hold.
//
// A place is a row beside the run; whether it counts is the run's own status,
// so however a run ends, its place is free from that moment. Every decision is
// made under one lock per group, so two replicas cannot both take the last
// place.
type WalkGroupStore interface {
	// WalkGroupPut creates a group or changes its number.
	WalkGroupPut(ctx context.Context, row WalkGroupRow) error
	// WalkGroupGet returns one group; *ErrNotFound when the tenant has none of
	// that name.
	WalkGroupGet(ctx context.Context, tenantID, name string) (WalkGroupUse, error)
	// WalkGroupList returns a tenant's groups by name, or every tenant's.
	WalkGroupList(ctx context.Context, tenantID string, allTenants bool) ([]WalkGroupUse, error)
	// WalkGroupDelete removes a group: ErrWalkGroupInUse while a walk of it
	// runs or waits, *ErrNotFound when there is none.
	WalkGroupDelete(ctx context.Context, tenantID, name string) error
	// SnapshotRestoreWalkGroup inserts a group, leaving a live row of the same
	// key alone; reports whether it inserted.
	SnapshotRestoreWalkGroup(ctx context.Context, row WalkGroupRow) (bool, error)

	// CreateWalkInGroup creates a walk's run row, running or queued, in a
	// session of its own, and its place; nothing at all when it refuses or
	// names a Holder. Refusals: *ErrNotFound{Kind: "walk_group"}, ErrWalkLimit (Reject
	// only), *WalkQueueFullError, and CreateRun's own.
	CreateWalkInGroup(ctx context.Context, identity RunIdentity, req WalkPlaceRequest) (WalkPlaced, error)
	// WalkQueueHeads returns the first waiting walk of every group that has
	// room for it.
	WalkQueueHeads(ctx context.Context) ([]WalkPlace, error)
	// StartWalkInGroup is StartQueuedRun for the first waiting walk of a group
	// with room: ErrWalkLimit when it is not first or there is no room,
	// ErrRunNotQueued when it no longer waits.
	StartWalkInGroup(ctx context.Context, runID string, identity RunIdentity) (Run, error)
	// WalkPlaceGet returns a run's place; ok is false for a run that holds
	// none.
	WalkPlaceGet(ctx context.Context, runID string) (place WalkPlace, ok bool, err error)
	// WalkQueuePositions returns where each of the named walks waits over its
	// whole group (1 = next); one that does not wait is absent.
	WalkQueuePositions(ctx context.Context, runIDs []string) (map[string]int, error)
	// SnapshotRestoreWalkPlace gives a restored queued run its place, last in
	// its group.
	SnapshotRestoreWalkPlace(ctx context.Context, place WalkPlace) error
}
