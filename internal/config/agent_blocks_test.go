package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// decisionBlock is an operator's list an agent may narrow.
const decisionBlock = `
decision:
  default: decide
  models: [decide, decide-deep, nimble-lit]
  provider: ollama-local
`

const decisionAgent = "agents:\n  router:\n    system_prompt: route\n    tools: [Decision]\n"

// TestAgentDecision_LoadsAndNarrowsOnlyWithinTheOperatorsList — an agent's
// block loads when every name is one the operator lists, and fails load,
// naming the agent and the name, when one is not. The operator's list is the
// ceiling: an agent's yaml cannot reach past it.
func TestAgentDecision_LoadsAndNarrowsOnlyWithinTheOperatorsList(t *testing.T) {
	head := decisionCfg(decisionBlock + decisionAgent + "    decision: ")
	cfg := mustLoadOn(t, head, "{ default: decide-deep, models: [decide-deep, nimble-lit] }\n")
	want := &AgentDecision{Default: "decide-deep", Models: []string{"decide-deep", "nimble-lit"}}
	if got := cfg.Agents["router"].Decision; !reflect.DeepEqual(got, want) {
		t.Errorf("agent decision = %+v, want %+v", got, want)
	}
	refuseEach(t, head, []refusal{
		{"a model outside the list", "{ models: [decide, clef] }", says{`agent "router"`, `decision.models: "clef" is not one of the decision models`}},
		{"a default outside the list", "{ default: plain }", says{`agent "router"`, `decision.default: "plain" is not one of the decision models`}},
		{"a default outside its own models", "{ default: decide, models: [decide-deep] }", says{`agent "router"`, `decision.default: "decide" is not one of decision.models`}},
		{"a model listed twice", "{ models: [decide, decide] }", says{`agent "router"`, `"decide" is listed twice`}},
	})
	// With no operator block there is nothing to narrow.
	refuseOn(t, decisionCfg(decisionAgent), "    decision: { models: [decide] }\n", "declares no decision models")
}

// TestAgentDecision_PickResolvesTheCallsModel — the rule the Decision tool
// applies: the agent's list bounds what a call may name; a call naming none
// gets the agent's default, else the operator's when the agent may name it,
// else the first of the agent's list.
func TestAgentDecision_PickResolvesTheCallsModel(t *testing.T) {
	operator := []string{"decide", "decide-deep", "nimble-lit"}
	for _, c := range []struct {
		name        string
		d           *AgentDecision
		asked       string
		want        string
		wantAllowed []string
		wantOK      bool
	}{
		{"no narrowing, none asked: the operator's default", nil, "", "decide", operator, true},
		{"no narrowing, a listed name", nil, "nimble-lit", "nimble-lit", operator, true},
		{"no narrowing, an unlisted name", nil, "clef", "clef", operator, false},
		{"narrowed, none asked: the agent's default",
			&AgentDecision{Default: "nimble-lit", Models: []string{"decide-deep", "nimble-lit"}}, "", "nimble-lit", []string{"decide-deep", "nimble-lit"}, true},
		{"narrowed with no default, the operator's default is inside",
			&AgentDecision{Models: []string{"decide-deep", "decide"}}, "", "decide", []string{"decide-deep", "decide"}, true},
		{"narrowed with no default, the operator's default is outside: the first listed",
			&AgentDecision{Models: []string{"nimble-lit", "decide-deep"}}, "", "nimble-lit", []string{"nimble-lit", "decide-deep"}, true},
		{"narrowed, a name inside", &AgentDecision{Models: []string{"decide-deep"}}, "decide-deep", "decide-deep", []string{"decide-deep"}, true},
		{"narrowed, an operator's name outside the agent's list", &AgentDecision{Models: []string{"decide-deep"}}, "decide", "decide", []string{"decide-deep"}, false},
		{"a default only: the list stays the operator's", &AgentDecision{Default: "decide-deep"}, "", "decide-deep", operator, true},
		{"a stored name the operator dropped is not allowed",
			&AgentDecision{Default: "gone", Models: []string{"gone", "decide-deep"}}, "gone", "gone", []string{"decide-deep"}, false},
		{"a dropped default falls through to what is left",
			&AgentDecision{Default: "gone", Models: []string{"gone", "decide-deep"}}, "", "decide-deep", []string{"decide-deep"}, true},
		{"every listed name dropped: nothing to ask", &AgentDecision{Models: []string{"gone"}}, "", "", nil, false},
	} {
		got, allowed, ok := c.d.Pick(c.asked, "decide", operator)
		if got != c.want || ok != c.wantOK || !reflect.DeepEqual(allowed, c.wantAllowed) {
			t.Errorf("%s: Pick = %q, %v, %v; want %q, %v, %v", c.name, got, allowed, ok, c.want, c.wantAllowed, c.wantOK)
		}
	}
}

// TestAgentDecision_ListingTheToolWithNoBlockWarns — the tool is not offered
// on a deployment that declares no decision models, so load says which agent
// lists it for nothing; with a block there is nothing to say.
func TestAgentDecision_ListingTheToolWithNoBlockWarns(t *testing.T) {
	cfg := mustLoadOn(t, decisionCfg(""), decisionAgent)
	if got := warningsSaying(cfg, "tools includes Decision"); len(got) != 1 || !strings.Contains(got[0], `agent "router"`) || !strings.Contains(got[0], "not offered") {
		t.Errorf("warnings = %q, want one naming the agent", cfg.Warnings)
	}
	cfg = mustLoadOn(t, decisionCfg(decisionBlock), decisionAgent)
	if warned(cfg, "tools includes Decision") {
		t.Errorf("warnings with a block = %q, want none", cfg.Warnings)
	}
}

func TestAgentRouting_SwitchAfterDefaultsTo20s(t *testing.T) {
	var none *AgentRouting
	for _, r := range []*AgentRouting{none, {QueueAware: true}, {QueueAware: true, SwitchAfterMS: 0}} {
		if got := r.SwitchAfter(); got != 20*time.Second {
			t.Errorf("%+v: SwitchAfter = %s, want 20s", r, got)
		}
	}
	if got := (&AgentRouting{QueueAware: true, SwitchAfterMS: 5000}).SwitchAfter(); got != 5*time.Second {
		t.Errorf("switch_after_ms 5000: %s, want 5s", got)
	}
}

func TestValidateAgentRouting(t *testing.T) {
	cases := []struct {
		name            string
		r               *AgentRouting
		provider, model string
		want            string // "" = accepted
	}{
		{"none", nil, "anthropic", "m", ""},
		{"tier-routed", &AgentRouting{QueueAware: true, SwitchAfterMS: 1000}, "", "", ""},
		{"pinned without queue_aware", &AgentRouting{SwitchAfterMS: 1000}, "anthropic", "m", ""},
		{"pinned provider", &AgentRouting{QueueAware: true}, "anthropic", "", "a provider/model pin has only one"},
		{"pinned model", &AgentRouting{QueueAware: true}, "", "local-medium", "a provider/model pin has only one"},
		{"negative switch_after_ms", &AgentRouting{QueueAware: true, SwitchAfterMS: -1}, "", "", "switch_after_ms must be >= 0"},
		{"switch_after_ms of a day", &AgentRouting{QueueAware: true, SwitchAfterMS: 24 * 60 * 60 * 1000}, "", "", ""},
		{"switch_after_ms past a day", &AgentRouting{QueueAware: true, SwitchAfterMS: 24*60*60*1000 + 1}, "", "", "switch_after_ms must be <= 86400000"},
		// Multiplied by time.Millisecond, 2^54 wraps to a negative duration,
		// under which every candidate's wait counts as over.
		{"switch_after_ms that overflows a duration", &AgentRouting{QueueAware: true, SwitchAfterMS: 1 << 54}, "", "", "switch_after_ms must be <= 86400000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateAgentRouting(c.r, c.provider, c.model)
			checkRefusal(t, err, c.want)
		})
	}
}

// Operator yaml is held to the same rule, naming the agent; a tier-routed
// agent's block loads as written.
func TestLoad_AgentRoutingIsValidatedAndRead(t *testing.T) {
	const base = "defaults: { provider: anthropic, model: x }\ntiers:\n  middle: [{ provider: anthropic, model: x }]\nagents:\n"
	cfg := mustLoadOn(t, base, "  busy-aware:\n    tier: middle\n    routing: { queue_aware: true, switch_after_ms: 15000 }\n")
	if r := cfg.Agents["busy-aware"].Routing; r == nil || !r.QueueAware || r.SwitchAfterMS != 15000 {
		t.Fatalf("routing = %+v, want queue_aware with 15000", r)
	}
	refuseOn(t, base, "  pinned:\n    provider: anthropic\n    model: x\n    routing: { queue_aware: true }\n", `agent "pinned"`, "routing.queue_aware")
}

func TestAgentTelemetry_LoadsNeverFromYAMLAndRefusesAnythingElse(t *testing.T) {
	cfg := mustLoadOn(t, speechBase, "agents:\n  secretive:\n    telemetry: { content_capture: never }\n  plain: {}\n")
	if !cfg.Agents["secretive"].Telemetry.NeverCapturesContent() {
		t.Errorf("secretive telemetry = %+v, want content_capture never", cfg.Agents["secretive"].Telemetry)
	}
	if got := cfg.Agents["plain"].Telemetry; got != nil || got.NeverCapturesContent() {
		t.Errorf("an agent without the block has telemetry %+v, want nil", got)
	}
	refuseTexts(t, speechBase+"agents:\n  a:\n    telemetry: ", [][2]string{
		{"{ content_capture: always }", `telemetry.content_capture must be "never" or unset`},
		{"{ content_capture: on }", `telemetry.content_capture must be "never" or unset`},
		{"{ content_capture: never, sampler: 1 }", `telemetry: unknown key "sampler"`},
	})
}

func TestMergeAgentTelemetry_AnOverlayCanOptOutButNeverBackIn(t *testing.T) {
	never := &AgentTelemetry{ContentCapture: AgentContentCaptureNever}
	if got := MergeAgentTelemetry(nil, nil); got != nil {
		t.Errorf("merge of nothing = %+v, want nil", got)
	}
	if got := MergeAgentTelemetry(nil, never); !got.NeverCapturesContent() || got == never {
		t.Errorf("opt-out overlay = %+v (aliased %v)", got, got == never)
	}
	if got := MergeAgentTelemetry(never, &AgentTelemetry{}); !got.NeverCapturesContent() {
		t.Errorf("an empty overlay removed the opt-out: %+v", got)
	}
}

// An agent's webhooks grant loads as written when every entry is an exact
// webhook name (RFC HX D7). One naming something no webhook could be called,
// listing a name twice, or naming more than MaxAgentWebhooks is refused at
// load rather than stored to grant nothing.
func TestLoadAgents_WebhooksGrantIsExactNames(t *testing.T) {
	const head = yamlDefaults + "agents:\n  a:\n    tools: [Webhook]\n    webhooks: "
	if got := strings.Join(mustLoadOn(t, head, "[deploy, notify-2]").Agents["a"].Webhooks, ","); got != "deploy,notify-2" {
		t.Errorf("loaded webhooks %q, want deploy,notify-2", got)
	}
	many := make([]string, MaxAgentWebhooks+1)
	for i := range many {
		many[i] = fmt.Sprintf("h%d", i)
	}
	refuseEach(t, head, []refusal{
		{"a wildcard", `["*"]`, says{"webhooks[0]"}},
		{"a pattern", `[deploy, "notify-*"]`, says{"webhooks[1]"}},
		{"an upper-case name", `[Deploy]`, says{"webhooks[0]"}},
		{"an empty name", `[""]`, says{"webhooks[0]"}},
		{"a duplicate", `[deploy, deploy]`, says{"listed twice"}},
		{"too many", "[" + strings.Join(many, ", ") + "]", says{"at most 64"}},
	})
	if err := ValidateAgentWebhooks(many[:MaxAgentWebhooks]); err != nil {
		t.Errorf("exactly %d names: %v", MaxAgentWebhooks, err)
	}
}

// The Webhook tool with no webhooks listed refuses every call: inert, as a
// def-authoring tool with no scope is. With a grant it is not.
func TestInertToolGrants_WebhookToolWithNoWebhooksIsInert(t *testing.T) {
	got := InertToolGrants(AgentDef{Tools: []string{"Webhook"}})
	if len(got) != 1 || got[0].Tool != "Webhook" || got[0].Gate != "webhooks" {
		t.Fatalf("got %+v, want one Webhook/webhooks entry", got)
	}
	if got := InertToolGrants(AgentDef{Tools: []string{"Webhook"}, Webhooks: []string{"deploy"}}); len(got) != 0 {
		t.Errorf("a granted Webhook tool was reported inert: %+v", got)
	}
}

// At boot each half of the grant is advised without the other: the tool with
// no webhooks, and webhooks with no tool to read them.
func TestAgentGateWarnings_WebhooksWithoutTheToolAndTheToolWithoutWebhooks(t *testing.T) {
	for _, tc := range []struct {
		what string
		def  AgentDef
		want string
	}{
		{"webhooks with no Webhook tool", AgentDef{Webhooks: []string{"deploy"}}, "the grant reaches nothing"},
		{"the Webhook tool with no webhooks", AgentDef{Tools: []string{"Webhook"}}, "every Webhook call will default-deny"},
		{"both", AgentDef{Tools: []string{"Webhook"}, Webhooks: []string{"deploy"}}, ""},
		{"neither", AgentDef{}, ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			got := strings.Join(agentGateWarnings("a", tc.def), "\n")
			if tc.want == "" {
				if strings.Contains(got, "webhooks") {
					t.Errorf("unexpected webhooks advisory: %s", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("advisories %q, want one saying %q", got, tc.want)
			}
		})
	}
}
