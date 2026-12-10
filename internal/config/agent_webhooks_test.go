package config

import (
	"fmt"
	"strings"
	"testing"
)

// An agent's webhooks grant loads as written when every entry is an exact
// webhook name (RFC HX D7).
func TestLoadAgents_WebhooksGrantLoads(t *testing.T) {
	cfg, err := Load(writeVolConfig(t, "agents:\n  a: { model: claude-sonnet-4-6, tools: [Webhook], webhooks: [deploy, notify-2] }\n"))
	if err != nil {
		t.Fatalf("a valid grant: %v", err)
	}
	if got := strings.Join(cfg.Agents["a"].Webhooks, ","); got != "deploy,notify-2" {
		t.Errorf("loaded webhooks %q, want deploy,notify-2", got)
	}
}

// A grant naming something no webhook could be called, listing a name twice,
// or naming more than MaxAgentWebhooks is refused at load rather than stored
// to grant nothing.
func TestLoadAgents_WebhooksGrantRefusesBadNamesDuplicatesAndTooMany(t *testing.T) {
	many := make([]string, MaxAgentWebhooks+1)
	for i := range many {
		many[i] = fmt.Sprintf("h%d", i)
	}
	for _, tc := range []struct{ what, list, mentions string }{
		{"a wildcard", `["*"]`, "webhooks[0]"},
		{"a pattern", `[deploy, "notify-*"]`, "webhooks[1]"},
		{"an upper-case name", `[Deploy]`, "webhooks[0]"},
		{"an empty name", `[""]`, "webhooks[0]"},
		{"a duplicate", `[deploy, deploy]`, "listed twice"},
		{"too many", "[" + strings.Join(many, ", ") + "]", "at most 64"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			_, err := Load(writeVolConfig(t, "agents:\n  a: { model: claude-sonnet-4-6, tools: [Webhook], webhooks: "+tc.list+" }\n"))
			if err == nil || !strings.Contains(err.Error(), tc.mentions) {
				t.Errorf("%s: %v, want an error mentioning %q", tc.list, err, tc.mentions)
			}
		})
	}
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
