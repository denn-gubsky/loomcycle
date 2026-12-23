package http

import (
	"context"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// inheritOverridesForChild applies the parent's overrides to a sub-run, when
// the child is the SAME DEFINITION (RFC DC D9).
//
// Three outcomes, and the middle one is the point:
//
//   - no parent overrides, or a DIFFERENT definition → the child runs on its own
//     definition, unchanged. This is the common case and is byte-identical to
//     before P5.
//   - same definition, and the override still validates → the child inherits.
//   - same definition, but the override no longer validates → the child runs on
//     its own definition and the runtime says why.
//
// That last case is why inheritance RE-VALIDATES rather than trusting what the
// parent holds. A definition can be promoted between the parent's start and the
// child's spawn, so an inherited model may be one the agent is no longer allowed
// — inheritance is a default, not a bypass.
//
// It DROPS rather than refuses, because inheritance is something the runtime
// offers rather than something the caller asked for. Failing a spawn over a
// default nobody requested would turn a promoted definition into an outage for
// every fan-out beneath it. A parent that wants a specific override on a child
// will be able to say so explicitly (P6), and that form should refuse.
func (s *Server) inheritOverridesForChild(
	ctx context.Context,
	def config.AgentDef,
	childCfg runConfigRecord,
	childDefID, childName string,
) (config.AgentDef, runConfigRecord) {
	parent := tools.PolicyOf(ctx).Overrides
	if len(parent.Record) == 0 {
		return def, childCfg
	}
	if !parent.SameDefinitionAs(childDefID, childName) {
		return def, childCfg
	}
	rec, ok := decodeRunConfig(parent.Record)
	// The parent's record as it is now, not as it started: a retune since then
	// is what the parent holds. A live parent used to offer the record it
	// started with and a resumed one the record it resumed with, so whether a
	// child inherited a retune depended on whether its parent had paused. The
	// start record stays the answer when the stored one cannot be read.
	if parent.RunID != "" && s.store != nil {
		if run, err := s.store.GetRun(ctx, parent.RunID); err == nil {
			if cur, curOK := decodeRunConfig(run.RunConfig); curOK {
				rec, ok = cur, true
			}
		}
	}
	if !ok {
		return def, childCfg
	}
	// Interruption only ever NARROWS the definition, so there is nothing to
	// re-validate and no reason to drop it: a run told not to ask a person must
	// not ask one through a copy of itself.
	childCfg.Interruption = rec.Interruption
	// A definition locked since the parent started takes nothing else from it
	// (the narrowing above still applies — it only ever takes away): the
	// parent's overrides were legal when it began, and are not for a run that
	// begins now. Dropped like any inherited override that no longer holds.
	if def.AllowOverrides != nil && !*def.AllowOverrides {
		slog.Warn("spawn: child does not inherit its parent's overrides — its definition no longer allows them", "agent", childName)
		return def, childCfg
	}
	ov := runOverrides{Routing: rec.Routing, Resources: rec.Resources, Tuning: rec.Tuning, QueueRouting: rec.QueueRouting}
	if ov.Routing.isZero() && ov.Resources.isZero() && ov.Tuning.isZero() && ov.QueueRouting == nil {
		return def, childCfg
	}

	inherited, err := s.effectiveDef(ctx, tools.RunIdentity(ctx).TenantID, def, ov)
	if err != nil {
		slog.Warn("spawn: child does not inherit its parent's overrides — they no longer validate "+
			"against the definition; the child runs on its own settings", "agent", childName, "err", err)
		return def, childCfg
	}

	// The child's OWN record carries what it inherited, so its row says what it
	// ran with and a resume restores the same thing. An inherited override that
	// lived only in memory would vanish on the child's first pause.
	childCfg.Routing = rec.Routing
	childCfg.Resources = rec.Resources
	childCfg.Tuning = rec.Tuning
	childCfg.QueueRouting = rec.QueueRouting.Clone()
	return inherited, childCfg
}
