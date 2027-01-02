package config

import (
	"strings"
	"testing"
)

func TestValidateAgentDefScope(t *testing.T) {
	for scope, want := range map[string]string{
		"named:coder":         "",
		"named:sdlc/*":        "",
		"named:sdlc/**":       "",
		"named:sdlc/review/*": "",
		// A bare wildcard grants every name at that depth, which is so close
		// to `any` that writing it is almost certainly a mistake; an operator
		// who means "everything" should say `any` (decision 7).
		"named:*":  "grants every agent name",
		"named:**": "grants every agent name",
		// A pattern the matcher can never match is refused rather than
		// granted-and-silent: each is a grant an operator would reasonably
		// write and then wait forever for. `**` means "all remaining
		// segments", so nothing can follow it, and a wildcard is a whole
		// segment: `sdlc*` reads like a prefix match and is not one.
		"named:sdlc/**/review": "must be last",
		"named:sdlc*":          "whole segment",
		"named:sdlc/rev*":      "whole segment",
		"named:*sdlc":          "whole segment",
		"named:a/**b/c":        "whole segment",
	} {
		t.Run(scope, func(t *testing.T) { wantRefusal(t, validateAgentDefScope(scope), want) })
	}
}

func TestValidateVolumeDefScope_KnowsTheGitSourceGrant(t *testing.T) {
	for scope, want := range map[string]string{
		"any": "", "named:repo": "", "source:git": "",
		"source:": "unknown scope", "source:svn": "unknown scope", "source:git ": "unknown scope", "git": "unknown scope",
		"named:": "requires a non-empty volume name",
	} {
		t.Run(scope, func(t *testing.T) { wantRefusal(t, validateVolumeDefScope(scope), want) })
	}
}

// `descendants` in a *_def_scopes gate never walked the lineage it promised:
// it granted every name, as `any` does. It is refused at load (RFC GD D1),
// in each field that takes the vocabulary, with the replacement named.
func TestLoad_ADescendantsDefScopeIsRefused(t *testing.T) {
	agent := yamlDefaults + `
agents:
  orchestrator:
    system_prompt: x
    tools: [AgentDef, ScheduleDef, A2AServerCardDef, A2AAgentDef]
    agent_def_scopes: [any]
    schedule_def_scopes: [any]
    a2a_server_card_def_scopes: [any]
    a2a_agent_def_scopes: [any]
`
	mustLoadYAML(t, agent)
	for _, field := range []string{"agent_def_scopes", "schedule_def_scopes", "a2a_server_card_def_scopes", "a2a_agent_def_scopes"} {
		t.Run(field, func(t *testing.T) {
			refuseYAML(t, strings.Replace(agent, " "+field+": [any]", " "+field+": [self, descendants]", 1), " "+field, "descendants is not supported")
		})
	}
}
