package workspacelink

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ErrCheckUnavailable is a Check that could not decide: the store did not
// answer. The publish is refused (503), never let through unchecked.
var ErrCheckUnavailable = errors.New("workspacelink: the check could not be made")

// ExposureLister reads a workspace's live exposures, each with its FluidUI
// tree.
type ExposureLister interface {
	WorkspaceExposureListByWorkspace(ctx context.Context, tenantID, workspaceID string) ([]store.WorkspaceExposure, error)
}

// SurfaceCheck is the Check that holds what a FluidUI surface's shell
// publishes to the surface's tree (RFC HM §5): on a workspace with a live
// surface, a message on events, input or state must be one a real click on
// that tree could send. A process in the workspace can publish as the shell
// does, so this, not the shell, is what keeps a forged event to what the
// agent left room for. A workspace with no surface, and every other
// channel, is checked by its declaration alone.
func SurfaceCheck(st ExposureLister) func(ctx context.Context, row store.WorkspaceRow, channel string, body []byte) error {
	return func(ctx context.Context, row store.WorkspaceRow, channel string, body []byte) error {
		switch channel {
		case fluid.ChannelEvents, fluid.ChannelInput, fluid.ChannelState:
		default:
			return nil
		}
		live, err := st.WorkspaceExposureListByWorkspace(ctx, row.TenantID, row.ID)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrCheckUnavailable, err)
		}
		for _, e := range live {
			if e.FluidTree == nil {
				continue
			}
			tree, err := fluid.ParseTree([]byte(*e.FluidTree))
			if err != nil {
				// The core wrote this tree; one it cannot read checks
				// nothing, so nothing passes.
				return fmt.Errorf("the surface's tree is unreadable: %w", err)
			}
			return fluid.CheckMessage(tree, channel, body)
		}
		return nil
	}
}
