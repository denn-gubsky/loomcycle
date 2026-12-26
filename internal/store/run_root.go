package store

import (
	"context"
	"fmt"
)

// MaxRunAncestry bounds the walk from a run up to its tree's root. Far deeper
// than any spawn tree; it exists so a corrupt chain cannot stall a caller.
const MaxRunAncestry = 64

// RootRunID is the id of the top-level run at the root of run's spawn tree,
// found by following parent_run_id up the stored rows — the id a live sub-run
// inherits from its parent's identity, which a resume or a run read has no
// parent to inherit from. A top-level run is its own root.
//
// When the chain cannot be followed to a top-level run (a pre-parent_run_id
// row's parent is unknown, a restored run's parent was not restored, a store
// fault, a cycle, another tenant's run), it returns run's own id with the
// reason: a resumed run then keeps its tree state to itself rather than
// guessing whose tree it joins, and a read says nothing.
func RootRunID(ctx context.Context, getRun func(context.Context, string) (Run, error), run Run) (string, error) {
	cur := run
	seen := map[string]bool{run.ID: true}
	for hops := 0; cur.ParentRunID != ""; hops++ {
		id := cur.ParentRunID
		if hops == MaxRunAncestry {
			return run.ID, fmt.Errorf("spawn tree deeper than %d runs above it", MaxRunAncestry)
		}
		if seen[id] {
			return run.ID, fmt.Errorf("its ancestry loops back to run %s", id)
		}
		seen[id] = true
		parent, err := getRun(ctx, id)
		if err != nil {
			return run.ID, fmt.Errorf("read ancestor run %s: %w", id, err)
		}
		if parent.ID != id {
			return run.ID, fmt.Errorf("ancestor run %s not found", id)
		}
		// A sub-run always shares its parent's tenant; a row that does not is
		// not one this run may share tree state with.
		if parent.TenantID != run.TenantID {
			return run.ID, fmt.Errorf("ancestor run %s is in another tenant", id)
		}
		cur = parent
	}
	return cur.ID, nil
}

// ServedRootRunID is a single-run read's root_run_id: RootRunID, or "" when the
// root cannot be told, so a reader is never handed a guess.
func ServedRootRunID(ctx context.Context, getRun func(context.Context, string) (Run, error), run Run) string {
	root, err := RootRunID(ctx, getRun, run)
	if err != nil {
		return ""
	}
	return root
}
