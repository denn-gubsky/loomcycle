package snapshot

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// captureWalkGroups reads every tenant's walk groups (RFC JR).
func captureWalkGroups(ctx context.Context, s store.Store, out *WalkGroupsSection) error {
	out.Version = SectionVersion
	rows, err := s.WalkGroupList(ctx, "", true)
	if err != nil {
		return fmt.Errorf("snapshot walk_groups: %w", err)
	}
	out.Entries = make([]WalkGroupEntry, 0, len(rows))
	for _, g := range rows {
		out.Entries = append(out.Entries, WalkGroupEntry{TenantID: g.TenantID, Name: g.Name, MaxRunning: g.MaxRunning,
			UpdatedAt: g.UpdatedAt.UTC(), UpdatedBy: g.UpdatedBy})
	}
	return nil
}

// restoreWalkGroupsSection restores the walk_groups section. A group the
// target already has keeps its number.
func restoreWalkGroupsSection(ctx context.Context, rs *restoreRun) error {
	raw, ok := rs.sections[migrations.SectionWalkGroups]
	if !ok {
		return nil
	}
	var sec WalkGroupsSection
	if err := decodeWithMigration(migrations.SectionWalkGroups, raw, &sec); err != nil {
		return err
	}
	for _, e := range sec.Entries {
		inserted, err := rs.s.SnapshotRestoreWalkGroup(ctx, store.WalkGroupRow{TenantID: e.TenantID, Name: e.Name, MaxRunning: e.MaxRunning,
			UpdatedAt: e.UpdatedAt, UpdatedBy: e.UpdatedBy})
		if err != nil {
			rs.result.Warnings = append(rs.result.Warnings, fmt.Sprintf("walk_group %s/%s: %v", e.TenantID, e.Name, err))
		} else if inserted {
			rs.result.WalkGroupsRestored++
		}
	}
	return nil
}
