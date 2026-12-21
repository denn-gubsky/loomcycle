package http

import (
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// suggestionsHeld reports, for a run of (tenant, user), whether the owner is
// over a token budget — hard or soft (RFC AW) — where a run does without the
// suggestion call (RFC IS). Never nil: the loop reads a missing check as
// "held" once budgets are enforced, so a server always answers.
func (s *Server) suggestionsHeld(tenantID, userID string) func() bool {
	return func() bool {
		if s.limits == nil {
			return false // no budgets configured: nothing to hold on
		}
		dec := s.limits.Check(tenantID, userID)
		return !dec.Allowed || len(dec.Soft) > 0
	}
}

// admitRunSuggestions refuses a run that turns suggestions on for an agent
// with no suggestions block (RFC IS Q2). The block is the agent author's
// consent to the extra call at every park; a run may turn suggestions off,
// or tune an agent's block, but not add one the author never wrote.
func admitRunSuggestions(agent string, def config.AgentDef, run *config.Suggestions) error {
	if run.On() && def.Suggestions == nil {
		return fmt.Errorf("%w: suggestions: agent %q has no suggestions block, so a run cannot turn them on", runner.ErrInvalidArgument, agent)
	}
	return nil
}
