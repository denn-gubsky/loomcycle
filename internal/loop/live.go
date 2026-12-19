package loop

import (
	"context"
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// LiveRun is a run as the loop lends it while it runs (RunOptions.OnLive):
// what a call from outside the loop needs to run as the run, and nothing it
// would have to rebuild from stored rows. RFC IO §4.3: a workspace program's
// call runs in the run's own dispatcher, under the run's own policy, through
// the run's own hooks.
type LiveRun struct {
	// Ctx is the run's ctx: its identity, policy (PolicyOf re-reads a live
	// ACL on each call), principal and the rest the loop stamped. It is
	// cancelled when the run ends.
	Ctx context.Context
	// AgentName is the run's agent.
	AgentName string
	// Dispatcher is the run's own, holding only the run's tools.
	Dispatcher *tools.Dispatcher
	// Emit is the run's emit: what it sends lands in the run's transcript
	// and its live stream.
	Emit func(providers.Event)
	// Provider and Model are what the run's turns were resolved to when it
	// was lent: its tiers, aliases, pin, user tier and operator-key
	// restriction already applied. A program's chat call (RFC IO §5.1) is
	// made on them, so it reaches no model the run could not. A fallback
	// the run takes later is not followed.
	Provider providers.Provider
	Model    string

	hooks *hooks.Dispatcher
}

// Call runs one call named name with input through the run's tool-use hooks,
// as a model's call goes through them: the pre-hooks may deny it or rewrite
// its input, run then runs with the input they leave, and the post-hooks see
// the result. id names the call to the hooks and in the events they emit.
//
// The hooks see iteration 0: a call from outside the loop belongs to no turn.
func (l LiveRun) Call(ctx context.Context, id, name string, input json.RawMessage, run func(context.Context, json.RawMessage) tools.Result) tools.Result {
	tu := providers.ToolUse{ID: id, Name: name, Input: input}
	return dispatchHooked(ctx, l.Dispatcher, tu, l.hooks, HookIdentity(ctx, l.AgentName, 0), l.Emit,
		func(c context.Context, tu providers.ToolUse) tools.Result {
			return run(tools.WithToolUseID(c, tu.ID), tu.Input)
		})
}
