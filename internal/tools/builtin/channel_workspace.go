package builtin

import (
	"context"
	"errors"
	"log/slog"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// The refusals of an "@<workspace>/<name>" channel (RFC HL §2, B3). Each is
// in the refusal's text, so an agent and a test can tell them apart.
const (
	// wsChannelNoWorkspace: the calling run has no ready workspace of that
	// name. Another run's workspace reads exactly the same: a workspace's
	// channels are its opening run's, and nobody else learns it exists.
	wsChannelNoWorkspace = "no_workspace"
	// wsChannelNotDeclared: the workspace declares no channel of that name.
	wsChannelNotDeclared = "not_declared"
	// wsChannelWrongDirection: the agent publishes only on a from: agent
	// channel, and reads (subscribe, peek, ack, await, listen) only a
	// from: app channel and _runtime.
	wsChannelWrongDirection = "wrong_direction"
)

// resolveWorkspaceChannel resolves an agent's "@<workspace>/<name>" for side
// ("publish", "subscribe" or "listen") on every call, from the calling run's
// own workspace row: a workspace's channels come and go while the run lives
// (open, op=channels, release), so no catalog built at run start can hold
// them. It returns the definition to read and write under, the declared
// channel, and a *channelRefusal when the name does not resolve.
//
// The channel is stored as _ws/<id>/<name> in the tenant scope with an empty
// scope id. No allowlist applies (RFC HL D2): only the run that opened the
// workspace resolves its channels. Nor does an isolated member's
// confinement to its own scopes: the channel is private to the workspace,
// not shared across the tenant, although it is stored in the tenant scope.
func (c *Channel) resolveWorkspaceChannel(ctx context.Context, side, ref string) (tools.ChannelDef, store.WorkspaceChannel, error) {
	wsName, name, ok := wsspec.ParseRef(ref)
	if !ok {
		return tools.ChannelDef{}, store.WorkspaceChannel{}, refuseChannel(errValidation,
			"Name a workspace channel as @<workspace>/<name>: the workspace as you opened it, a channel it declared.",
			"Channel tool: %q is not a workspace channel name", ref)
	}
	noWorkspace := refuseChannel(errNotFound, "Name a workspace this run opened and has not released; op=list_channels lists its channels.",
		"Channel tool: channel %q refused (%s): this run has no workspace %q", ref, wsChannelNoWorkspace, wsName)
	runID := tools.RunID(ctx)
	if c == nil || c.Store == nil || runID == "" {
		return tools.ChannelDef{}, store.WorkspaceChannel{}, noWorkspace
	}
	row, err := c.Store.WorkspaceGetByName(ctx, tools.RunIdentity(ctx).TenantID, runID, wsName)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return tools.ChannelDef{}, store.WorkspaceChannel{}, noWorkspace
	case err != nil:
		return tools.ChannelDef{}, store.WorkspaceChannel{}, err
	case row.State != store.WorkspaceReady:
		// A released workspace's channels are dropped with it, and a lost
		// one's application is gone: neither is read or written.
		return tools.ChannelDef{}, store.WorkspaceChannel{}, refuseChannel(errNotFound, "Open the workspace again, and declare its channels, to use them.",
			"Channel tool: channel %q refused (%s): workspace %q is %s", ref, wsChannelNoWorkspace, wsName, row.State)
	}
	ch, declared := declaredChannel(row.Channels, name)
	if !declared {
		return tools.ChannelDef{}, store.WorkspaceChannel{}, refuseChannel(errNotFound, "Use a channel the workspace declared (op=list_channels), or declare it with the Workspace tool.",
			"Channel tool: channel %q refused (%s): workspace %q declares no channel %q", ref, wsChannelNotDeclared, wsName, name)
	}
	if side == "publish" {
		if ch.From != store.WorkspaceChannelFromAgent {
			return tools.ChannelDef{}, store.WorkspaceChannel{}, refuseChannel(errPermission, "Read this channel (listen, subscribe, peek, await); publish on a channel declared from: agent.",
				"Channel tool: channel %q refused (%s): the workspace's application publishes on it, the agent reads it", ref, wsChannelWrongDirection)
		}
	} else if ch.From != store.WorkspaceChannelFromApp {
		return tools.ChannelDef{}, store.WorkspaceChannel{}, refuseChannel(errPermission, "Publish on this channel; read the channels declared from: app.",
			"Channel tool: channel %q refused (%s): the agent publishes on it, the workspace's application reads it", ref, wsChannelWrongDirection)
	}
	def := tools.ChannelDef{
		Name: wsspec.StoredName(row.ID, name), Scope: "tenant",
		DefaultTTL: ch.TTLSeconds, MaxMessages: ch.MaxMessages,
	}
	return def, ch, nil
}

// declaredChannel is the channel name of a declaration: a declared one, or
// _runtime, which every workspace with a declaration has and which reads
// like a from: app channel (the runtime publishes, the agent reads). A
// workspace with no declaration has neither.
func declaredChannel(decl *store.WorkspaceChannels, name string) (store.WorkspaceChannel, bool) {
	if decl == nil || len(*decl) == 0 {
		return store.WorkspaceChannel{}, false
	}
	if name == wsspec.RuntimeChannel {
		return store.WorkspaceChannel{From: store.WorkspaceChannelFromApp}, true
	}
	ch, ok := (*decl)[name]
	return ch, ok
}

// checkWorkspacePublish checks an agent's message against the from: agent
// channel it publishes on: its max_bytes and schema, and a ttl no longer
// than the channel's. Its max_per_minute is the application's bound, not the
// agent's (RFC HL P2 ruling 8).
func checkWorkspacePublish(ref string, ch store.WorkspaceChannel, value []byte, ttl int64) error {
	if err := workspacelink.ValidateMessage(ch, value); err != nil {
		return refuseChannel(errValidation, "Send a value the channel's declaration accepts (its max_bytes and schema).",
			"Channel tool: publish on %q refused: %s", ref, err.Error())
	}
	if ttl < 0 {
		return refuseChannel(errValidation, "Omit ttl, or pass a positive one no longer than the channel's ttl_s.",
			"Channel tool: publish on %q refused: ttl %d is negative", ref, ttl)
	}
	if ch.TTLSeconds > 0 && ttl > int64(ch.TTLSeconds) {
		return refuseChannel(errValidation, "Omit ttl, or pass one no longer than the channel's ttl_s.",
			"Channel tool: publish on %q refused: ttl %d is longer than the channel's ttl_s %d", ref, ttl, ch.TTLSeconds)
	}
	return nil
}

// workspaceChannelsOf lists the calling run's workspace channels, as
// list_channels reports them: every declared channel of each of its ready
// workspaces, and each one's _runtime. Informational: a store fault leaves
// the list out and is logged.
func (c *Channel) workspaceChannelsOf(ctx context.Context) []map[string]any {
	runID := tools.RunID(ctx)
	if c.Store == nil || runID == "" {
		return nil
	}
	rows, err := c.Store.WorkspaceListByOwnerRun(ctx, tools.RunIdentity(ctx).TenantID, runID)
	if err != nil {
		slog.WarnContext(ctx, "channel: list the run's workspace channels", "run_id", runID, "err", err)
		return nil
	}
	var out []map[string]any
	for _, row := range rows {
		if row.State != store.WorkspaceReady || row.Channels == nil || len(*row.Channels) == 0 {
			continue
		}
		names := make([]string, 0, len(*row.Channels))
		for name := range *row.Channels {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			ch := (*row.Channels)[name]
			entry := map[string]any{"channel": wsspec.RefPrefix + row.Name + "/" + name, "from": ch.From}
			if ch.From == store.WorkspaceChannelFromApp {
				entry["wake"] = ch.Wake
				entry["listen"] = ch.Listen == nil || *ch.Listen
			}
			out = append(out, entry)
		}
		out = append(out, map[string]any{"channel": wsspec.RefPrefix + row.Name + "/" + wsspec.RuntimeChannel, "from": "runtime", "wake": true, "listen": true})
	}
	return out
}
