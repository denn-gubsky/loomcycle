package tools

import (
	"context"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ChannelListener is a top-level run's listening (RFC HL §1): the Channel
// tool's listen and unlisten ops reach the run's pump through it. The server
// stamps one on the context of each top-level run it starts or resumes. A
// sub-agent's context inherits its parent's, so the tool compares RunID with
// the calling run's before using it: a run listens only through its own.
type ChannelListener interface {
	// RunID is the run this listener belongs to.
	RunID() string
	// Refusal is why this run may not listen to an ordinary channel ("" =
	// it may): ChannelListenOff, ChannelListenStateful.
	Refusal() string
	// WorkspaceRefusal is why it may not listen to its own workspaces'
	// channels ("" = it may). Either switch, channel_listen or
	// workspace.link, lets it (RFC HL P2 ruling 1).
	WorkspaceRefusal() string
	// Listen starts reading a channel for the run (or changes its wake),
	// and records it in the run's transcript so a resume listens again.
	Listen(ctx context.Context, req ChannelListenRequest) error
	// Unlisten stops reading the channel the run listens to as name, and
	// reports whether it did.
	Unlisten(ctx context.Context, name string) (bool, error)
	// Apply makes the run listen to what its workspace ws declares (RFC HL
	// B4): each from: app channel with its wake, unless it says listen:
	// false, and _runtime with wake; every other "@<ws>/" channel it
	// listened to is unlistened. A new listen starts from the oldest
	// message. decl replaces whatever was applied before, explicit listens
	// and unlistens of ws's channels included; nil drops them all. ws must
	// be the calling run's own. A run that may not listen to workspace
	// channels gets ChannelApplied.Off, not an error.
	Apply(ctx context.Context, ws store.WorkspaceRow, decl store.WorkspaceChannels) (ChannelApplied, error)
}

// ChannelApplied is what Apply did: the workspace's channels the run now
// listens to, as "@<ws>/<name>" in name order, or why it listens to none.
type ChannelApplied struct {
	Listening []string
	// Off is why the run does not listen ("" = it does): ChannelListenOff,
	// ChannelListenStateful or ChannelListenNotTopLevel. Such a run reads
	// its workspace's channels with subscribe or await (RFC HL P2 ruling 4).
	Off string
}

// ApplyWorkspaceChannels is Apply through the calling run's own listener:
// what the Workspace tool calls when a workspace declares channels. A
// sub-agent, a team member or a call from outside a run has none, and gets
// Off ChannelListenNotTopLevel.
func ApplyWorkspaceChannels(ctx context.Context, ws store.WorkspaceRow, decl store.WorkspaceChannels) (ChannelApplied, error) {
	l := ChannelListenerOf(ctx)
	if l == nil {
		return ChannelApplied{Off: ChannelListenNotTopLevel}, nil
	}
	return l.Apply(ctx, ws, decl)
}

// ChannelListenRequest is one listen, resolved by the Channel tool: the
// channel as the agent named it, the name it is stored under, and the scope
// identity it is read under.
type ChannelListenRequest struct {
	Name     string
	Stored   string
	TenantID string
	Scope    string
	ScopeID  string
	Wake     bool
	// From is "now" (default) or "oldest".
	From string
}

// Why a run may not listen.
const (
	// ChannelListenOff: the operator has not enabled channel_listen.
	ChannelListenOff = "listen_off"
	// ChannelListenStateful: a stateful run's turns are the operator's words,
	// and a channel message is not (RFC HL P1).
	ChannelListenStateful = "stateful"
	// ChannelListenNotTopLevel: the caller is not a top-level run with a
	// listener of its own (a sub-agent, a team member, a call from outside
	// any run). It reads with subscribe or await.
	ChannelListenNotTopLevel = "not_top_level"
)

// ErrChannelListenLimit refuses a listen past channel_listen.max_per_run.
var ErrChannelListenLimit = errors.New("the run listens to as many channels as it may (channel_listen.max_per_run)")

type ctxKeyChannelListener struct{}

// WithChannelListener stamps a run's listener on ctx.
func WithChannelListener(ctx context.Context, l ChannelListener) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyChannelListener{}, l)
}

// ChannelListenerOf returns the listener of the run calling with ctx, or nil
// when it has none of its own (a sub-agent, a call from outside any run).
func ChannelListenerOf(ctx context.Context) ChannelListener {
	l, ok := ctx.Value(ctxKeyChannelListener{}).(ChannelListener)
	if !ok || l == nil || l.RunID() == "" || l.RunID() != RunID(ctx) {
		return nil
	}
	return l
}
