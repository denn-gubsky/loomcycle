package lifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ownerAlive is the one gate every lifecycle entry point that acts for an
// owner taken from a run passes, at its top, before any side effect (RFC IH
// §6.13.5). It refuses ErrOwnerGone when the owner's subject has a
// deletion mark and:
//
//   - no user row was made after the mark (the user is deleted, or made
//     again only before it), or
//   - the mark is at or after the start of the calling run, or of any run
//     above it in its spawn tree up to its root (o.RootRunID included): the
//     run outlived its user, whatever user is made again under the subject
//     later, or
//   - a run of that tree cannot be found: with a mark, a missing run is
//     never read as alive;
//
// and whenever the user's row is an erasure's tombstone, mark or none.
//
// A fault is returned, never read as alive. No mark is alive. A run with no
// user, or the MCP server's principal, has no user to outlive.
//
// The entry points: every Open (ephemeral, root and durable), DiscardParked,
// GetDurable, ListParked, Expose, PersistSurface, AdoptSurface and the
// template ops (SaveTemplate, FindTemplate, GetTemplate, Templates,
// DeleteTemplate); a park (parkSurface) closes the surface instead of
// keeping it. A new entry point
// that acts for a run's owner calls it too, and joins the parity test
// TestOwnerAlive_EveryEntryPointRefusesARunThatOutlivedItsUser.
func (m *Manager) ownerAlive(ctx context.Context, o Owner) error {
	if o.UserID == "" || o.IsPrincipal() || o.RunID == "" {
		return nil
	}
	row, rowErr := m.store.UserGet(ctx, o.TenantID, o.UserID)
	var nf *store.ErrNotFound
	noRow := errors.As(rowErr, &nf)
	switch {
	case rowErr != nil && !noRow:
		return rowErr
	case !noRow && !row.ErasedAt.IsZero():
		// An erasure's tombstone is gone, mark or none (one erased before
		// marks existed has none).
		return ErrOwnerGone
	}
	at, marked, err := m.store.UserLastDeletedAt(ctx, o.TenantID, o.UserID)
	if err != nil || !marked {
		return err
	}
	if noRow || row.TenantID != o.TenantID || !row.CreatedAt.After(at) {
		return ErrOwnerGone
	}
	seen := map[string]bool{}
	for _, id := range []string{o.RunID, o.RootRunID} {
		for hop := 0; id != "" && !seen[id]; hop++ {
			if hop >= maxSpawnDepth {
				return fmt.Errorf("%w: run %s's spawn tree is deeper than %d", ErrOwnerGone, o.RunID, maxSpawnDepth)
			}
			seen[id] = true
			run, err := m.store.GetRun(ctx, id)
			if errors.As(err, &nf) {
				return ErrOwnerGone
			}
			if err != nil {
				return err
			}
			if !at.Before(run.StartedAt) {
				return ErrOwnerGone
			}
			id = run.ParentRunID
		}
	}
	return nil
}
