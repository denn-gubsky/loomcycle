package config

import (
	"slices"
	"strings"
	"testing"
)

func TestInertToolGrants_ReportsOnlyGatesThatStillGrantNothing(t *testing.T) {
	ws := func(w AgentWorkspace) *AgentWorkspace { w.Ops = []string{"exec"}; return &w }
	for _, tc := range []struct {
		name string
		def  AgentDef
		want []string // "tool: gate", in a stable order
	}{
		{"a def-authoring tool with no scope", AgentDef{Tools: []string{"AgentDef"}}, []string{"AgentDef: agent_def_scopes"}},
		{"a gate the operator set", AgentDef{Tools: []string{"AgentDef"}, AgentDefScopes: []string{"self"}}, nil},
		{"several at once", AgentDef{Tools: []string{"VolumeDef", "AgentDef", "Channel"}},
			[]string{"AgentDef: agent_def_scopes", "VolumeDef: volume_def_scopes", "Channel: channels"}},
		// THE POINT OF THE FILTER. These now resolve to what the caller owns,
		// so an event for them would fire on nearly every run — which is how
		// a signal becomes noise and then gets ignored.
		{"Memory, History and Evaluation", AgentDef{Tools: []string{"Memory", "History", "Evaluation"}}, nil},
		// crypto_scopes is a per-op gate: an unset one leaves the keyless ops
		// working, and the event says that every call is refused.
		{"Crypto with no scopes", AgentDef{Tools: []string{"Crypto"}}, nil},

		{"Channel with no side of the ACL", AgentDef{Tools: []string{"Channel"}}, []string{"Channel: channels"}},
		// Half-granted is not inert: publish works, and listen is an op too.
		{"Channel with publish only", AgentDef{Tools: []string{"Channel"}, Channels: AgentChannelACL{Publish: []string{"x"}}}, nil},
		{"Channel with listen only", AgentDef{Tools: []string{"Channel"}, Channels: AgentChannelACL{Listen: []string{"x"}}}, nil},
		// The agent's own workspace channels (@<workspace>/<name>) need no
		// allowlist (RFC HL §2), but only an agent that can open a workspace
		// has any.
		{"Channel with workspace.link", AgentDef{Tools: []string{"Workspace", "Channel"}, Workspace: ws(AgentWorkspace{Open: true, Link: true})}, nil},
		{"Channel in a workspace without link", AgentDef{Tools: []string{"Workspace", "Channel"}, Workspace: ws(AgentWorkspace{Open: true})}, []string{"Channel: channels"}},
		{"Channel with link but no Workspace tool", AgentDef{Tools: []string{"Channel"}, Workspace: ws(AgentWorkspace{Open: true, Link: true})}, []string{"Channel: channels"}},
		{"Channel with link but not open", AgentDef{Tools: []string{"Workspace", "Channel"}, Workspace: ws(AgentWorkspace{Link: true})}, []string{"Channel: channels"}},

		// RFC HM: Surface needs the workspace block's surface grant, and the
		// Workspace tool that opens the workspace it shows on.
		{"Surface without its grant", AgentDef{Tools: []string{"Workspace", "Surface"}, Workspace: ws(AgentWorkspace{Open: true})}, []string{"Surface: workspace.surface"}},
		{"Surface with no workspace block", AgentDef{Tools: []string{"Surface"}}, []string{"Surface: workspace.surface"}},
		{"Surface without the Workspace tool", AgentDef{Tools: []string{"Surface"}, Workspace: ws(AgentWorkspace{Open: true, Link: true, Expose: true, Surface: true})}, []string{"Surface: tools"}},
		{"Surface granted", AgentDef{Tools: []string{"Workspace", "Surface"}, Workspace: ws(AgentWorkspace{Open: true, Link: true, Expose: true, Surface: true})}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			channel := false
			for _, g := range InertToolGrants(tc.def) {
				got = append(got, g.Tool+": "+g.Gate)
				channel = channel || g.Tool == "Channel"
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("inert = %q, want %q", got, tc.want)
			}
			// The boot advisory and the run-start notice must agree.
			if advised := strings.Contains(strings.Join(agentGateWarnings("app", tc.def), "\n"), "tools includes Channel"); advised != channel {
				t.Errorf("Channel advised at boot = %v, reported inert = %v", advised, channel)
			}
		})
	}
}

// The message names the gate and the fix, not just the tool: which yaml key
// governs a tool is not guessable from its name. ScheduleDef and the A2A def
// tools are never given to a run, so they are inert even with their gate set,
// and theirs says to drop the tool, not to set a scope that changes nothing.
func TestInertToolGrants_TheMessageSaysWhatToDo(t *testing.T) {
	operatorOnly := []string{"not available to agents", "Drop the tool"}
	for _, tc := range []struct {
		def   AgentDef
		wants []string
	}{
		{AgentDef{Tools: []string{"VolumeDef"}}, []string{"VolumeDef", "volume_def_scopes", "named:"}},
		{AgentDef{Tools: []string{"ScheduleDef"}}, operatorOnly},
		{AgentDef{Tools: []string{"ScheduleDef"}, ScheduleDefScopes: []string{"any"}}, operatorOnly},
		{AgentDef{Tools: []string{"A2AServerCardDef"}, A2AServerCardDefScopes: []string{"any"}}, operatorOnly},
		{AgentDef{Tools: []string{"A2AAgentDef"}, A2AAgentDefScopes: []string{"any"}}, operatorOnly},
	} {
		got := InertToolGrants(tc.def)
		if len(got) != 1 {
			t.Errorf("%v: got %+v, want one grant", tc.def.Tools, got)
			continue
		}
		for _, want := range tc.wants {
			if !strings.Contains(got[0].Message, want) {
				t.Errorf("%v: message does not say %q: %s", tc.def.Tools, want, got[0].Message)
			}
		}
	}
}

// A warning that states the wrong consequence is worse than none: it sends an
// operator to fix what is not broken and teaches them to ignore the channel.
// An unset memory_scopes resolves to the caller's own data and an unset
// evaluation_scopes to submit_self; the def-authoring gates and Channel still
// grant nothing, and must still say so.
func TestAgentGateWarnings_SayWhatAGateDoes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		def          AgentDef
		want, absent string // want "" = no advice at all
	}{
		{"Memory", AgentDef{Tools: []string{"Memory"}}, "caller's own data", "default-deny"},
		{"Evaluation", AgentDef{Tools: []string{"Evaluation"}}, "submit_self", "default-deny"},
		{"AgentDef", AgentDef{Tools: []string{"AgentDef"}}, "will default-deny", ""},
		{"Channel", AgentDef{Tools: []string{"Channel"}}, "will default-deny", ""},
		// Reporting someone's own decision back at them as a problem is how a
		// check earns being ignored.
		{"gates the operator set", AgentDef{Tools: []string{"Memory", "Evaluation", "AgentDef"},
			MemoryScopes: []string{"agent"}, EvaluationScopes: []string{"submit_self"}, AgentDefScopes: []string{"self"}}, "", ""},
		// Core blocks live in the AGENT scope and the default is the caller's
		// own, so "it defaults" is no reassurance here.
		{"core blocks", AgentDef{Tools: []string{"Memory"}, CoreBlocks: []CoreBlock{{Label: "task"}}}, "NOT the agent scope", ""},

		// The tool without scopes still runs its keyless ops; scopes without
		// the tool reach nothing.
		{"Crypto without scopes", AgentDef{Tools: []string{"Crypto"}}, "only the keyless Crypto ops will work", ""},
		{"scopes without Crypto", AgentDef{Tools: []string{"Read"}, CryptoScopes: []string{"user"}}, "crypto_scopes is set but Crypto is not in tools", ""},
		{"Crypto with scopes", AgentDef{Tools: []string{"Crypto"}, CryptoScopes: []string{"agent"}}, "", ""},
		// An explicit deny-all is the operator saying keyless-only.
		{"Crypto with deny-all", AgentDef{Tools: []string{"Crypto"}, CryptoScopes: []string{"-*"}}, "", ""},
		{"deny-all without Crypto", AgentDef{CryptoScopes: []string{"-*"}}, "", ""},
		{"neither", AgentDef{Tools: []string{"Read"}}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(agentGateWarnings("a", tc.def), "\n")
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) || tc.absent != "" && strings.Contains(got, tc.absent) {
				t.Errorf("advice %q; want %q and not %q", got, tc.want, tc.absent)
			}
		})
	}
}
