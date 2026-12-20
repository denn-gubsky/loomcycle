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
	// made on them first, so it reaches no model the run could not; when
	// that fails it moves down the run's cascade through Fallback. A
	// fallback the run's own turns take later does not move them.
	Provider providers.Provider
	Model    string

	// FallbackPolicy and ReResolve are the run's own (RunOptions'), read
	// through Fallback.
	FallbackPolicy FallbackPolicy
	ReResolve      func(ctx context.Context, failedProvider, failedModel string, cause error) (providers.Provider, string, string, error)

	hooks *hooks.Dispatcher
}

// Fallback is where a call outside the loop that failed on (failedProvider,
// failedModel) with cause goes next down the run's own provider cascade, as
// the loop's fallback moves the run's turns: only under the run's fallback
// policy, only for an error the loop cascades on, within the policy's
// attempts (attempts is how many moves the caller has made), and through the
// run's own re-resolve, which keeps its tenant, agent, user tier, routing and
// operator-key restriction. ok is false when the call should fail as it is.
//
// The caller checks the target as the loop would (a vision gate for an image,
// the `use model:` rule) and emits nothing on the run's behalf: the call is
// its own, not one of the run's turns.
func (l LiveRun) Fallback(ctx context.Context, failedProvider, failedModel string, cause error, attempts int) (providers.Provider, string, bool) {
	if _, ok := fallbackEligible(l.FallbackPolicy, l.ReResolve != nil, attempts, cause); !ok || ctx.Err() != nil {
		return nil, "", false
	}
	p, model, _, err := l.ReResolve(ctx, failedProvider, failedModel, cause)
	if err != nil || p == nil {
		return nil, "", false
	}
	return p, model, true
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
