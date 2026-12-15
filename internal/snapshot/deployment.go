package snapshot

// The deployment section: the stored deployment id (RFC IF Q3b). Its hash
// labels the shared tenant "" in the git commit author's fallback address,
// so a restore ADOPTS it, replacing the target's: a deployment moved by
// snapshot keeps the addresses its people's commits were made under. The id
// is not secret; its label is in every such address.

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// DeploymentSection carries the deployment id.
type DeploymentSection struct {
	Version string `json:"version"`
	ID      string `json:"id"`
}

// captureDeployment reads the stored id without creating one. out stays nil
// when none is stored (a store no runtime booted on), so such a capture is
// byte-identical to one taken before the section existed.
func captureDeployment(ctx context.Context, s store.Store, out **DeploymentSection) error {
	id, err := s.DeploymentIDGet(ctx)
	if nf := (*store.ErrNotFound)(nil); errors.As(err, &nf) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("snapshot deployment: %w", err)
	}
	*out = &DeploymentSection{Version: SectionVersion, ID: id}
	return nil
}

// restoreDeploymentSection adopts the carried id (its place:
// restoreSectionOrder). An id of the wrong shape, or a failed write, is a
// warning: the target keeps its own id and the rest of the restore goes on.
// The adopted id goes into the refresh, so the caller relabels this replica
// at once.
func restoreDeploymentSection(ctx context.Context, rs *restoreRun) error {
	raw, ok := rs.sections[migrations.SectionDeployment]
	if !ok {
		return nil
	}
	var sec DeploymentSection
	if err := decodeWithMigration(migrations.SectionDeployment, raw, &sec); err != nil {
		return err
	}
	if !store.ValidDeploymentID(sec.ID) {
		rs.result.Warnings = append(rs.result.Warnings, "deployment: skipped: the id is not 32 lower-case hex digits; this host keeps its own")
		return nil
	}
	if cur, err := rs.s.DeploymentIDGet(ctx); err == nil && cur == sec.ID {
		return nil
	}
	if err := rs.s.DeploymentIDSet(ctx, sec.ID); err != nil {
		rs.result.Warnings = append(rs.result.Warnings, fmt.Sprintf("deployment: skipped: %v; this host keeps its own id", err))
		return nil
	}
	rs.result.DeploymentIDAdopted = true
	rs.result.Refresh.DeploymentID = sec.ID
	rs.result.Warnings = append(rs.result.Warnings,
		"deployment: adopted the source's deployment id, so commits for the shared tenant use the source's address label; other replicas use it after their next restart")
	return nil
}
