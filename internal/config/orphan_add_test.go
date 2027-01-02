package config

import (
	"strings"
	"testing"
)

// Both fan-out caps were DOCUMENTED as operator-tunable while nothing populated
// them: the scheduler always fell through to its own defaults. Unset stays 0,
// which the scheduler reads as "use my documented defaults", NOT as unbounded.
func TestConsolidationCaps_AreOperatorTunable(t *testing.T) {
	for _, c := range []struct {
		targets, concurrency         string
		wantTargets, wantConcurrency int
	}{{"9", "2", 9, 2}, {"", "", 0, 0}} {
		t.Setenv("LOOMCYCLE_MAX_CONSOLIDATION_TARGETS", c.targets)
		t.Setenv("LOOMCYCLE_MAX_CONSOLIDATION_CONCURRENCY", c.concurrency)
		env := mustLoadYAML(t, "agents: {}\n").Env
		if env.MaxConsolidationTargets != c.wantTargets || env.MaxConsolidationConcurrency != c.wantConcurrency {
			t.Errorf("env (%q, %q): caps = (%d, %d), want (%d, %d)", c.targets, c.concurrency,
				env.MaxConsolidationTargets, env.MaxConsolidationConcurrency, c.wantTargets, c.wantConcurrency)
		}
	}
}

// `add` ENQUEUES: it returns "pending" and hands the turns to a background
// pass. With no pass draining a scope, nothing becomes durable memory, so the
// agent looks like it is remembering while a later recall finds nothing. That
// is silent and slow, which is why it is a boot-time advisory — and why it has
// to go away once the operator wires a consolidator: a warning that stays put
// after the fix trains operators to ignore warnings.
func TestOrphanAddWarnings_OneLinePerScopeNothingDrains(t *testing.T) {
	mem := func(scopes ...string) AgentDef {
		return AgentDef{Tools: []string{"Memory", "Read"}, MemoryScopes: scopes}
	}
	consolidator := mem("user")
	consolidator.MemoryConsolidation = true
	hourly := func(agent string, enabled bool) map[string]ScheduledRun {
		return map[string]ScheduledRun{"memory-consolidation": {Agent: agent, Enabled: enabled, Schedule: "0 * * * *"}}
	}
	const undrained = "no enabled scheduled run drains it"
	for _, c := range []struct {
		name      string
		agents    map[string]AgentDef
		schedules map[string]ScheduledRun
		want      []string // the one warning's phrases; nil = no warning
		not       string
	}{
		// It names the scope, the culprits and the fix.
		{"no schedule at all", map[string]AgentDef{"chat": mem("user")}, nil,
			says{`memory scope "user"`, "chat", undrained, "memory_consolidation: true"}, ""},
		{"a scheduled consolidator covers the scope", map[string]AgentDef{"chat": mem("user"), "memory/consolidator": consolidator}, hourly("memory/consolidator", true), nil, ""},
		// The sweeper skips enabled:false, so it is no coverage. But this is the
		// common case (a consolidation bundle ships staged off because a pass is
		// real spend), and telling that operator to add a scheduled run reads as
		// not noticing what they installed: name the schedule to enable instead.
		{"the schedule is disabled", map[string]AgentDef{"chat": mem("user"), "memory/consolidator": consolidator}, hourly("memory/consolidator", false),
			says{`memory scope "user"`, "is disabled", "memory-consolidation"}, undrained},
		// A consolidator of the user scope does not drain the agent scope.
		{"coverage is per scope", map[string]AgentDef{"chat": mem("user", "agent"), "memory/consolidator": consolidator}, hourly("memory/consolidator", true),
			says{`memory scope "agent"`}, ""},
		// One line per scope, not one per agent: a wall of warnings at boot is the
		// same as none. Names are sorted, so the output is stable.
		{"many agents, one scope", map[string]AgentDef{"zeta": mem("user"), "alpha": mem("user"), "mid": mem("user")}, nil,
			says{"3 agent(s)", "alpha, mid, zeta"}, ""},
		{"no Memory tool", map[string]AgentDef{"a": {Tools: []string{"Read"}, MemoryScopes: []string{"user"}}}, nil, nil, ""},
		{"Memory with no scopes, denied and warned about elsewhere", map[string]AgentDef{"a": {Tools: []string{"Memory"}}}, nil, nil, ""},
		// It holds the tool and the scope too, so a naive check would flag the very
		// thing that does the draining.
		{"the consolidator is not its own orphan", map[string]AgentDef{"memory/consolidator": consolidator}, nil, nil, ""},
		// A schedule may name an agent that exists only as a substrate def, which
		// config load cannot see: a false "you're covered" is worse than a warning
		// the operator can dismiss.
		{"the schedule's agent is not in yaml", map[string]AgentDef{"chat": mem("user")}, hourly("not-in-yaml", true), says{`memory scope "user"`, undrained}, ""},
		// Every consolidation op default-denies for an agent without the grant.
		{"the schedule's agent lacks the grant", map[string]AgentDef{"chat": mem("user"), "reporter": mem("user")}, hourly("reporter", true), says{`memory scope "user"`, undrained}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := orphanAddWarnings(c.agents, c.schedules)
			if c.want == nil {
				if len(got) != 0 {
					t.Errorf("warnings = %q, want none", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("warnings = %q, want exactly 1", got)
			}
			for _, want := range c.want {
				if !strings.Contains(got[0], want) {
					t.Errorf("warning %q does not say %q", got[0], want)
				}
			}
			if c.not != "" && strings.Contains(got[0], c.not) {
				t.Errorf("warning %q says %q", got[0], c.not)
			}
		})
	}
}
