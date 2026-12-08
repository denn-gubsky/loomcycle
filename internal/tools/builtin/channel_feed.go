package builtin

import (
	"context"
	"errors"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// ResolveReadable resolves a channel the calling run names as its Channel
// tool would for a read: the run's channel grant, the channel's declared
// scope resolved for the run, tenant isolation and an isolated member's
// confinement, all as a peek checks them. It returns the name the channel's
// messages are stored under, its scope and scope id. A FluidUI channel feed
// (RFC HR §3.4) listens only where this says the run could read: the
// surface reads with the run's authority, resolved once at declaration and
// never from the model's words afterwards.
//
// A workspace's own channels are refused: they are the agent's
// conversation with its workspace, not data.
func (c *Channel) ResolveReadable(ctx context.Context, name string) (string, store.MemoryScope, string, error) {
	if strings.HasPrefix(name, wsspec.RefPrefix) || wsspec.IsReservedChannelName(name) {
		return "", "", "", errors.New("a workspace's own channel is its conversation with you, not data a feed can read")
	}
	policy := tools.PolicyOf(ctx).Channel
	if policy.Channels == nil && c.Catalog != nil {
		policy.Channels = c.Catalog(ctx)
	}
	def, scope, scopeID, err := c.resolveChannel(ctx, policy, "subscribe", name)
	if err != nil {
		var r *channelRefusal
		if errors.As(err, &r) {
			return "", "", "", errors.New(r.msg)
		}
		return "", "", "", err
	}
	return def.Name, scope, scopeID, nil
}
