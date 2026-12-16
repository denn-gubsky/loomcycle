package workspacelink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ErrCheckUnavailable is a Check that could not decide: the store did not
// answer. The publish is refused (503), never let through unchecked.
var ErrCheckUnavailable = errors.New("workspacelink: the check could not be made")

// ErrSurfaceOwned is a program's publish on a channel only the person using
// the workspace's surface writes, through the core (RFC HM Amendment 1).
var ErrSurfaceOwned = errors.New("workspacelink: the surface's page publishes here, through the runtime")

// ExposureLister reads a workspace's live exposures, each with its FluidUI
// tree.
type ExposureLister interface {
	WorkspaceExposureListByWorkspace(ctx context.Context, tenantID, workspaceID string) ([]store.WorkspaceExposure, error)
}

// SurfaceCheck is the Check that keeps a workspace's programs off the
// person's channels (RFC HM §5, Amendments 1, 2): on a workspace with a
// live surface, events, input and state are written only by the core, for
// the person using the page. A workspace with no surface, and every other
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
			// The core publishes every message on a surface's channels, for
			// the person using its page (RFC HM Amendments 1, 2): no
			// program in the workspace may.
			return fmt.Errorf("%w: %s carries the person's own events and input, which the runtime publishes", ErrSurfaceOwned, channel)
		}
		return nil
	}
}

// SurfaceChannels is the declaration a FluidUI surface adds to its
// workspace's (RFC HM §3): the channels the core publishes the person's
// events and input on, and their state.
func SurfaceChannels() map[string]store.WorkspaceChannel {
	no := false
	return map[string]store.WorkspaceChannel{
		fluid.ChannelEvents: {From: store.WorkspaceChannelFromApp, Wake: true},
		fluid.ChannelInput:  {From: store.WorkspaceChannelFromApp},
		fluid.ChannelState:  {From: store.WorkspaceChannelFromApp, MaxMessages: 1, Listen: &no},
	}
}

// ParkedSurfaceChannels is the declaration a parked persistent surface's
// intake publishes against (RFC IH §6.13.4): its workspace declares nothing
// while parked, so the surface's own channels are held to SurfaceChannels'
// bounds, resolved as any declaration is, with events kept as long as the
// page lives unused (D27: a queued event does not expire before the page
// itself would).
func ParkedSurfaceChannels(eventsTTL time.Duration) (store.WorkspaceChannels, error) {
	raw, err := json.Marshal(SurfaceChannels())
	if err != nil {
		return nil, err
	}
	decl, err := ParseDeclaration(raw, len(fluid.Channels))
	if err != nil {
		return nil, err
	}
	if ev, ok := decl[fluid.ChannelEvents]; ok && eventsTTL > 0 {
		ev.TTLSeconds = int(eventsTTL / time.Second)
		decl[fluid.ChannelEvents] = ev
	}
	return decl, nil
}
