package snapshot

// The deployment section: the stored deployment id (RFC IF Q3b), and that the
// default of who may author code is closed (RFC JF). Its hash
// labels the shared tenant "" in the git commit author's fallback address,
// so a restore ADOPTS it, replacing the target's: a deployment moved by
// snapshot keeps the addresses its people's commits were made under. The id
// is not secret; its label is in every such address.
//
// The closed mark goes the other way round: a restore sets it and never takes
// it off the target. It stands for principals this deployment had, whom the
// source of the snapshot knows nothing of.

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// DeploymentSection carries the deployment id and the closed mark.
type DeploymentSection struct {
	Version string `json:"version"`
	ID      string `json:"id"`
	// CodeAuthoringClosed: see store.CodeAuthorStore.
	CodeAuthoringClosed bool `json:"code_authoring_closed,omitempty"`
}

// captureDeployment reads the stored id without creating one. out stays nil
// when there is neither an id nor a mark (a store no runtime booted on), so
// such a capture is byte-identical to one taken before the section existed.
func captureDeployment(ctx context.Context, s store.Store, out **DeploymentSection) error {
	id, err := s.DeploymentIDGet(ctx)
	if nf := (*store.ErrNotFound)(nil); err != nil && !errors.As(err, &nf) {
		return fmt.Errorf("snapshot deployment: %w", err)
	}
	closed, err := s.CodeAuthoringClosed(ctx)
	if err != nil {
		return fmt.Errorf("snapshot deployment: %w", err)
	}
	if id == "" && !closed {
		return nil
	}
	*out = &DeploymentSection{Version: SectionVersion, ID: id, CodeAuthoringClosed: closed}
	return nil
}

// restoreDeploymentSection adopts the carried id (its place:
// restoreSectionOrder). An id of the wrong shape, or a failed write, is a
// warning: the target keeps its own id and the rest of the restore goes on.
// The adopted id goes into the refresh, so the caller relabels this replica
// at once. A closed mark that cannot be stored stops the restore instead: the
// definitions come after it, and this host would let anybody add code to them.
func restoreDeploymentSection(ctx context.Context, rs *restoreRun) error {
	raw, ok := rs.sections[migrations.SectionDeployment]
	if !ok {
		return nil
	}
	var sec DeploymentSection
	if err := decodeWithMigration(migrations.SectionDeployment, raw, &sec); err != nil {
		return err
	}
	if sec.CodeAuthoringClosed {
		if err := rs.s.CodeAuthoringClose(ctx); err != nil {
			return fmt.Errorf("deployment: %w", err)
		}
		rs.result.Refresh.CodeAuthoringClosed = true
		if sec.ID == "" {
			return nil // a source that stored no id
		}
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
