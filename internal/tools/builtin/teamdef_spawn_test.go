package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HV §4a (owner ruling 2026-12-11): a team walk's members are not bound by
// the spawn list of the run that starts it (Q1), so a bounded agent holding
// TeamDef could otherwise write a team naming any agent and run it. An in-run
// TeamDef create or fork by an author with a spawn list may name only members
// that list allows. The team's own ./x agents are exempt; an operator's team
// and op=run are unchanged.

func spawnBoundAuthor(entries ...string) context.Context {
	ctx := localAuthorCtx("", []string{"any"}, []string{"TeamDef", "Agent", "Read"})
	l := config.SpawnList(entries)
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Spawn = &l })
}

func oneAgentTeam(agent string) string {
	return `{"entry":"work","states":[{"state":"work","handler":{"kind":"agent","agent":"` + agent + `"}},
	  {"state":"done","handler":{"kind":"terminal"}}],
	  "transitions":[{"from":"work","to":"done","on":"success"}]}`
}

const fanTeam = `{"entry":"fan","states":[
  {"state":"fan","handler":{"kind":"parallel","agents":["sdlc/static","static-one"],"consolidator":"sdlc/static"}},
  {"state":"done","handler":{"kind":"terminal"}}],
  "transitions":[{"from":"fan","to":"done","on":"success"}]}`

func TestTeamDefCreate_ABoundedAuthorNamesOnlyMembersItsSpawnListAllows(t *testing.T) {
	tool, _ := localTeamFixture(t)
	bounded := spawnBoundAuthor("sdlc/*")

	wantRefused(t, teamOp(t, tool, bounded, "create", "out", oneAgentTeam("static-one")),
		"a member outside the author's spawn list", "static-one", "spawn")
	wantRefused(t, teamOp(t, tool, bounded, "create", "fan", fanTeam),
		"a parallel state with one member outside the list", "static-one")
	if res := teamOp(t, tool, bounded, "create", "in", oneAgentTeam("sdlc/static")); res.IsError {
		t.Errorf("a member within the list refused: %s", res.Text)
	}
	// The team's own agents are the team's, not reach into the registry. (The
	// local agent's own body is authored by this bounded author, so it carries
	// a spawn list within the author's: the AgentDef ceiling.)
	none := spawnBoundAuthor()
	if res := teamOp(t, tool, none, "create", "sdlc", localTeam(`{"tier":"middle","tools":["Read"],"system_prompt":"You review.","spawn":[]}`)); res.IsError {
		t.Errorf("a team-local member refused for an author with spawn []: %s", res.Text)
	}

	// verify reports it, with the place.
	res := teamOp(t, tool, bounded, "verify", "fan", fanTeam)
	var report struct {
		Valid  bool `json:"valid"`
		Issues []struct{ Kind, Severity, Path, Agent string }
	}
	if err := json.Unmarshal([]byte(res.Text), &report); err != nil {
		t.Fatalf("verify: %s", res.Text)
	}
	if report.Valid || len(report.Issues) != 1 || report.Issues[0].Kind != "spawn_authority" ||
		report.Issues[0].Severity != "refused" || report.Issues[0].Path != "states[0].handler.agents[1]" || report.Issues[0].Agent != "static-one" {
		t.Errorf("verify = %s, want one spawn_authority refusal at states[0].handler.agents[1]", res.Text)
	}
}

func TestTeamDefCreate_UnboundedAuthorAndOperatorNameAnyMember(t *testing.T) {
	tool, ctx := localTeamFixture(t) // an in-run author with no spawn list
	if res := teamOp(t, tool, ctx, "create", "any", oneAgentTeam("static-one")); res.IsError {
		t.Errorf("an unbounded author refused: %s", res.Text)
	}
	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	l := config.SpawnList{"sdlc/*"}
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.Spawn = &l })
	if res := teamOp(t, tool, op, "create", "ops", oneAgentTeam("static-one")); res.IsError {
		t.Errorf("an operator's team refused: %s", res.Text)
	}
}

// A fork is judged on the definition it would store: a bounded author may not
// keep a member its list does not allow, even when it changes nothing else.
func TestTeamDefFork_ABoundedAuthorMayNotKeepAMemberOutsideItsList(t *testing.T) {
	tool, ctx := localTeamFixture(t)
	if res := teamOp(t, tool, ctx, "create", "wide", oneAgentTeam("static-one")); res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	bounded := spawnBoundAuthor("sdlc/*")
	wantRefused(t, teamOp(t, tool, bounded, "fork", "wide", `{}`),
		"a fork keeping a member outside the list", "static-one")
	if res := teamOp(t, tool, bounded, "fork", "wide", oneAgentTeam("sdlc/static")); res.IsError {
		t.Errorf("a fork naming a member within the list refused: %s", res.Text)
	}
}
