package builtin

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// spawnAuthorityIssues holds an in-run team author to its own `spawn:` list
// (RFC HV §4a, owner ruling 2026-12-11). A walk's members are not checked
// against the spawn list of the run that starts the walk (ruling Q1), so
// without this a run bound by spawn: [chat/*] that holds TeamDef could write a
// team naming any agent and run it. Each member a state or a starter's
// fan-out names must be one the author's list allows; the team's own "./x"
// agents are the team's, not reach into the registry, and are exempt.
//
// The definition judged is the one that would be stored, so a fork is held to
// the members it keeps as well as the ones it adds. The operator plane and a
// member off-run are not bounded (a member holds no spawn list), and an
// author whose own definition sets no spawn is unbounded.
func spawnAuthorityIssues(ctx context.Context, def teamgraph.Definition) []teamIssue {
	if tools.IsOperatorPlane(ctx) || tools.IsOffRunPlane(ctx) {
		return nil
	}
	author := tools.PolicyOf(ctx).Spawn
	if author == nil {
		return nil
	}
	var out []teamIssue
	for _, ref := range teamgraph.AgentRefs(def) {
		if _, isLocal := teamgraph.LocalRef(ref.Agent); isLocal {
			continue
		}
		if config.SpawnAllows(author, ref.Agent) {
			continue
		}
		out = append(out, teamIssue{
			Kind: teamIssueSpawnAuthority, Severity: severityRefused, Path: ref.Path, State: ref.State, Field: ref.Field, Agent: ref.Agent,
			Detail: fmt.Sprintf("state %q runs agent %q, which this agent's spawn list does not allow — a team may only start what its author may", ref.State, ref.Agent),
		})
	}
	return out
}
