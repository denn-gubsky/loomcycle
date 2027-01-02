package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC JR walk groups. The decisions are sqlshared's (walk_groups.go); here is
// the transaction they are made in.

// inWalkGroup runs fn in a transaction holding the group's lock, which every
// replica takes before it counts the group's walks.
func (s *Store) inWalkGroup(ctx context.Context, tenantID, name string, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("walk group: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('loomcycle/walk-group/' || $1::text || '/' || $2::text, 0))`, tenantID, name); err != nil {
		return fmt.Errorf("lock walk group: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) WalkGroupPut(ctx context.Context, row store.WalkGroupRow) error {
	return sqlshared.WalkGroupPut(ctx, s.shared(), row)
}

func (s *Store) WalkGroupGet(ctx context.Context, tenantID, name string) (store.WalkGroupUse, error) {
	return sqlshared.WalkGroupGet(ctx, s.shared(), tenantID, name)
}

func (s *Store) WalkGroupList(ctx context.Context, tenantID string, allTenants bool) ([]store.WalkGroupUse, error) {
	return sqlshared.WalkGroupList(ctx, s.shared(), tenantID, allTenants)
}

func (s *Store) SnapshotRestoreWalkGroup(ctx context.Context, row store.WalkGroupRow) (bool, error) {
	return sqlshared.SnapshotRestoreWalkGroup(ctx, s.shared(), row)
}

func (s *Store) WalkQueueHeads(ctx context.Context) ([]store.WalkPlace, error) {
	return sqlshared.WalkQueueHeads(ctx, s.shared())
}

func (s *Store) WalkPlaceGet(ctx context.Context, runID string) (store.WalkPlace, bool, error) {
	return sqlshared.WalkPlaceGet(ctx, s.shared(), runID)
}

func (s *Store) WalkQueuePositions(ctx context.Context, runIDs []string) (map[string]int, error) {
	return sqlshared.WalkQueuePositions(ctx, s.shared(), runIDs)
}

func (s *Store) WalkGroupDelete(ctx context.Context, tenantID, name string) error {
	return s.inWalkGroup(ctx, tenantID, name, func(tx pgx.Tx) error {
		return sqlshared.WalkGroupDeleteTx(ctx, sqlshared.PostgresTx(tx), tenantID, name)
	})
}

func (s *Store) SnapshotRestoreWalkPlace(ctx context.Context, p store.WalkPlace) error {
	return s.inWalkGroup(ctx, p.TenantID, p.Group, func(tx pgx.Tx) error {
		return sqlshared.WalkPlaceInsertTx(ctx, sqlshared.PostgresTx(tx), p, nil)
	})
}

func (s *Store) CreateWalkInGroup(ctx context.Context, identity store.RunIdentity, req store.WalkPlaceRequest) (store.WalkPlaced, error) {
	var out store.WalkPlaced
	err := s.inWalkGroup(ctx, identity.TenantID, req.Group, func(tx pgx.Tx) error {
		q := sqlshared.PostgresTx(tx)
		status, position, holder, err := sqlshared.WalkPlaceDecideTx(ctx, q, identity.TenantID, identity.UserID, req)
		if err != nil || holder != "" {
			out.Holder = holder
			return err
		}
		place := store.WalkPlace{TenantID: identity.TenantID, Group: req.Group, ChunkScope: req.ChunkScope, ChunkID: req.ChunkID}
		var input json.RawMessage
		if status == store.RunQueued {
			place.Waited = req.Waited
			if !req.Waited {
				// No replica owns it: any of them may start it.
				input, identity.ReplicaID = req.Input, ""
			}
		}
		sess, err := createSession(ctx, tx, identity.TenantID, identity.AgentID, identity.UserID)
		if err != nil {
			return err
		}
		if out.Run, err = s.createRun(ctx, tx, sess.ID, identity, status, nil); err != nil {
			return err
		}
		out.Position, place.RunID = position, out.Run.ID
		return sqlshared.WalkPlaceInsertTx(ctx, q, place, input)
	})
	if err != nil {
		return store.WalkPlaced{}, err
	}
	return out, nil
}

func (s *Store) StartWalkInGroup(ctx context.Context, runID string, identity store.RunIdentity) (store.Run, error) {
	place, ok, err := s.WalkPlaceGet(ctx, runID)
	if err != nil {
		return store.Run{}, err
	}
	if !ok {
		return store.Run{}, store.ErrRunNotQueued
	}
	err = s.inWalkGroup(ctx, place.TenantID, place.Group, func(tx pgx.Tx) error {
		if err := sqlshared.WalkPlaceMayStartTx(ctx, sqlshared.PostgresTx(tx), place); err != nil {
			return err
		}
		n, err := s.startRun(ctx, tx, runID, identity, store.RunQueued, nil)
		if err == nil && n == 0 {
			err = store.ErrRunNotQueued
		}
		return err
	})
	if err != nil {
		return store.Run{}, err
	}
	return s.GetRun(ctx, runID)
}
