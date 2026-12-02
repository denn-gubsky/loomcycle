package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// execListen asks the runtime to read a channel for this run (RFC HL §1).
// The channel is resolved as subscribe resolves it, against the listen
// allowlist; the run's own listener records the listen and starts reading.
func (c *Channel) execListen(ctx context.Context, policy tools.ChannelPolicyValue, in channelInput) (tools.Result, error) {
	l, refusal := c.listener(ctx, in.Channel)
	if refusal != nil {
		return *refusal, nil
	}
	from := in.From
	switch from {
	case "", "now":
		from = "now"
	case "oldest":
	default:
		return errValidation(fmt.Sprintf("listen: from %q is not now or oldest", in.From), "Pass from: now (the default) or oldest."), nil
	}
	def, scope, scopeID, err := c.resolveChannel(ctx, policy, "listen", in.Channel)
	if err != nil {
		return channelFailure("listen: ", err), nil
	}
	err = l.Listen(ctx, tools.ChannelListenRequest{
		Name: in.Channel, Stored: def.Name, TenantID: tools.RunIdentity(ctx).TenantID,
		Scope: string(scope), ScopeID: scopeID, Wake: in.Wake, From: from,
	})
	if errors.Is(err, tools.ErrChannelListenLimit) {
		return errBusiness("Channel tool: listen refused (limit): "+err.Error(), "Unlisten a channel you no longer need, then listen again."), nil
	}
	if err != nil {
		return errFrom("listen: "+err.Error(), err), nil
	}
	return okJSON(map[string]any{"channel": in.Channel, "listening": true, "wake": in.Wake, "from": from})
}

// ResolveListen resolves a channel for a listen as op=listen does, against
// the run policy, identity and isolation on ctx, and returns the name it is
// stored under with the scope identity it is read under. A resumed run asks
// it again for each channel its transcript says it listened to: a listen is
// read on and on, so an allowlist narrowed since must end it (RFC HL §1).
// st is read for a workspace's "@<workspace>/<name>" (RFC HL §2): a
// workspace released, or a channel its declaration dropped, while the run
// was away no longer resolves, and the resume does not listen to it again.
func ResolveListen(ctx context.Context, st store.Store, name string) (stored string, scope store.MemoryScope, scopeID string, err error) {
	// resolveChannel reads only the receiver's Store.
	def, scope, scopeID, err := (&Channel{Store: st}).resolveChannel(ctx, tools.PolicyOf(ctx).Channel, "listen", name)
	if err != nil {
		return "", "", "", err
	}
	return def.Name, scope, scopeID, nil
}

// execUnlisten stops reading a channel the run listens to.
func (c *Channel) execUnlisten(ctx context.Context, in channelInput) (tools.Result, error) {
	l, refusal := c.listener(ctx, in.Channel)
	if refusal != nil {
		return *refusal, nil
	}
	if in.Channel == "" {
		return errValidation("missing required field: channel", "Pass `channel`: a channel this run listens to."), nil
	}
	was, err := l.Unlisten(ctx, in.Channel)
	if err != nil {
		return errFrom("unlisten: "+err.Error(), err), nil
	}
	return okJSON(map[string]any{"channel": in.Channel, "listening": false, "was_listening": was})
}

// listener is the calling run's own listener, or the refusal that says why
// it cannot listen to the channel named name: a workspace's "@" channel
// has its own switch (RFC HL P2 ruling 1).
func (c *Channel) listener(ctx context.Context, name string) (tools.ChannelListener, *tools.Result) {
	l := tools.ChannelListenerOf(ctx)
	if l == nil {
		r := errBusiness("Channel tool: listen refused ("+tools.ChannelListenNotTopLevel+"): only a top-level run listens to a channel; a sub-agent, a team member or a call from outside a run cannot",
			"Use subscribe or await to read the channel instead.")
		return nil, &r
	}
	refusal := l.Refusal()
	if strings.HasPrefix(name, wsspec.RefPrefix) {
		refusal = l.WorkspaceRefusal()
	}
	switch refusal {
	case "":
		return l, nil
	case tools.ChannelListenOff:
		r := errBusiness("Channel tool: listen refused (listen_off): the operator has not enabled channel_listen on this runtime",
			"Use subscribe or await to read the channel instead, or ask an operator to enable channel_listen.")
		if strings.HasPrefix(name, wsspec.RefPrefix) {
			r = errBusiness("Channel tool: listen refused (listen_off): the operator has enabled neither channel_listen nor workspace.link on this runtime",
				"Use subscribe or await to read the channel instead.")
		}
		return nil, &r
	case tools.ChannelListenStateful:
		r := errBusiness("Channel tool: listen refused (stateful): a run whose context is stateful does not take channel messages",
			"Use subscribe or await to read the channel instead.")
		return nil, &r
	default:
		r := errBusiness("Channel tool: listen refused ("+refusal+")", "Use subscribe or await to read the channel instead.")
		return nil, &r
	}
}
