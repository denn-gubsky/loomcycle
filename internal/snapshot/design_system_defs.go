package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HM Amendment 4 §A4.9: a tenant's stored FluidUI design systems travel
// with their active pointers. A design carries no secret and names nothing
// on the host (fonts are named by role, colours are values), so a restore
// re-checks the body as create does and inserts what the target lacks.

// DesignSystemDefsSection carries every tenant's stored design versions.
type DesignSystemDefsSection struct {
	Version string                 `json:"version"`
	Entries []DesignSystemDefEntry `json:"entries"`
}

// DesignSystemDefEntry is one design_system_defs row.
type DesignSystemDefEntry struct {
	DefID            string          `json:"def_id"`
	TenantID         string          `json:"tenant_id,omitempty"`
	Name             string          `json:"name"`
	Version          int             `json:"version"`
	ParentDefID      string          `json:"parent_def_id,omitempty"`
	Definition       json.RawMessage `json:"definition"`
	Description      string          `json:"description,omitempty"`
	ContentSHA256    string          `json:"content_sha256"`
	CreatedAt        time.Time       `json:"created_at"`
	CreatedByAgentID string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID   string          `json:"created_by_run_id,omitempty"`
	Retired          bool            `json:"retired"`
}

// DesignSystemDefActiveSection carries every tenant's active pointers.
type DesignSystemDefActiveSection struct {
	Version string                       `json:"version"`
	Entries []DesignSystemDefActiveEntry `json:"entries"`
}

// DesignSystemDefActiveEntry is one design_system_def_active row.
type DesignSystemDefActiveEntry struct {
	TenantID          string    `json:"tenant_id,omitempty"`
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
}

func captureDesignSystemDefs(ctx context.Context, s store.Store, out *DesignSystemDefsSection, active *DesignSystemDefActiveSection) error {
	out.Version, active.Version = SectionVersion, SectionVersion
	rows, err := s.SnapshotReadDesignSystemDefs(ctx)
	if err != nil {
		return fmt.Errorf("snapshot design_system_defs: %w", err)
	}
	out.Entries = make([]DesignSystemDefEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, DesignSystemDefEntry{
			DefID: r.DefID, TenantID: r.TenantID, Name: r.Name, Version: r.Version, ParentDefID: r.ParentDefID,
			Definition: r.Definition, Description: r.Description, ContentSHA256: r.ContentSHA256,
			CreatedAt: r.CreatedAt, CreatedByAgentID: r.CreatedByAgentID, CreatedByRunID: r.CreatedByRunID, Retired: r.Retired,
		})
	}
	ptrs, err := s.SnapshotReadDesignSystemDefActive(ctx)
	if err != nil {
		return fmt.Errorf("snapshot design_system_def_active: %w", err)
	}
	active.Entries = make([]DesignSystemDefActiveEntry, 0, len(ptrs))
	for _, p := range ptrs {
		active.Entries = append(active.Entries, DesignSystemDefActiveEntry(p))
	}
	return nil
}

// validRestoredDesign holds a captured body to what create holds a new one
// to: a name a stored design may take, a whole design over the contrast
// floor, stored compacted as create stores it.
func validRestoredDesign(e DesignSystemDefEntry) error {
	if err := fluid.ValidateStoredDesignName(e.Name); err != nil {
		return err
	}
	canonical, _, err := fluid.CheckStoredDesign(e.Name, e.Definition)
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, e.Definition) {
		return fmt.Errorf("the definition is not stored as create stores it (compacted)")
	}
	return nil
}

func restoreDesignSystemDefsSection(ctx context.Context, rs *restoreRun) error {
	s, sections, result := rs.s, rs.sections, rs.result
	rawSection, ok := sections[migrations.SectionDesignSystemDefs]
	if !ok {
		return nil
	}
	var sec DesignSystemDefsSection
	if err := decodeWithMigration(migrations.SectionDesignSystemDefs, rawSection, &sec); err != nil {
		return err
	}
	for _, e := range sec.Entries {
		where := fmt.Sprintf("design_system_def %s v%d (def %s)", qualifiedName(e.TenantID, e.Name), e.Version, e.DefID)
		if err := validRestoredDesign(e); err != nil {
			result.DesignSystemDefsRefused++
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: not restored: it fails the validation an author would face on this host: %v", where, err))
			continue
		}
		inserted, err := s.SnapshotRestoreDesignSystemDef(ctx, store.DesignSystemDefRow{
			DefID: e.DefID, TenantID: e.TenantID, Name: e.Name, Version: e.Version, ParentDefID: e.ParentDefID,
			Definition: e.Definition, Description: e.Description, ContentSHA256: e.ContentSHA256,
			CreatedAt: e.CreatedAt, CreatedByAgentID: e.CreatedByAgentID, CreatedByRunID: e.CreatedByRunID, Retired: e.Retired,
		})
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: %v", where, err))
			continue
		}
		if inserted {
			result.DesignSystemDefsRestored++
		}
	}
	return nil
}

// restoreDesignSystemDefActiveSection restores a pointer only to a live
// version of its own tenant and name; the store's insert checks both.
func restoreDesignSystemDefActiveSection(ctx context.Context, rs *restoreRun) error {
	s, sections, result := rs.s, rs.sections, rs.result
	rawSection, ok := sections[migrations.SectionDesignSystemDefActive]
	if !ok {
		return nil
	}
	var sec DesignSystemDefActiveSection
	if err := decodeWithMigration(migrations.SectionDesignSystemDefActive, rawSection, &sec); err != nil {
		return err
	}
	for _, e := range sec.Entries {
		inserted, err := s.SnapshotRestoreDesignSystemDefActive(ctx, store.DesignSystemDefActiveEntry(e))
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("design_system_def_active %s: %v", qualifiedName(e.TenantID, e.Name), err))
			continue
		}
		if inserted {
			result.DesignSystemDefActiveRestored++
		}
	}
	return nil
}
