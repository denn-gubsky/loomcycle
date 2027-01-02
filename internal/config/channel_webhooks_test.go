package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A yaml channel's hooks and webhooks load as written.
func TestLoad_ChannelHooksAndWebhooks(t *testing.T) {
	cfg := mustLoadYAML(t, `
channels:
  inbox:
    scope: global
    hooks:
      channel_publish:
        - screen
        - {name: redact, url: "https://hooks.example/redact", fail_mode: closed}
  orders:
    scope: tenant
    webhooks:
      - {name: crm, params: {topic: orders, limit: 3, live: true}}
      - name: audit-sink
  mine:
    scope: user
    webhooks: [{name: crm, params: {topic: inbox}}]
  _system/heartbeat/1m:
    scope: global
    publisher: system
    period: 1m
    webhooks: [{name: ops-pager}]
`)
	if ch := cfg.Channels["inbox"]; !ch.HasHooks() || len(ch.Hooks["channel_publish"]) != 2 {
		t.Errorf("hooks = %+v", ch.Hooks)
	}
	if ws := cfg.Channels["mine"].Webhooks; len(ws) != 1 || ws[0].Name != "crm" {
		t.Errorf("a user-scope channel's webhooks = %+v, want accepted", ws)
	}
	ws := cfg.Channels["orders"].Webhooks
	if len(ws) != 2 || ws[0].Name != "crm" || ws[0].Params["topic"] != "orders" || ws[1].Name != "audit-sink" {
		t.Fatalf("webhooks = %+v", ws)
	}
	raw, err := ws[0].ParamsJSON()
	if err != nil || string(raw["limit"]) != "3" || string(raw["live"]) != "true" || string(raw["topic"]) != `"orders"` {
		t.Errorf("ParamsJSON = %v, %v", raw, err)
	}
}

func TestLoad_RefusesAChannelDeclaration(t *testing.T) {
	const (
		screen = "scope: global, hooks: {channel_publish: [screen]}"
		team   = "reserved for a team's own channels"
		ws     = "reserved for a workspace's own channels"
	)
	nine := make([]string, 9)
	for i := range nine {
		nine[i] = fmt.Sprintf("{name: w%d}", i)
	}
	for _, tc := range []struct{ channel, fields, want string }{
		// A hook is refused where it could not work or would recurse: a run's
		// event, and the runtime's own channels.
		{"inbox", "scope: global, hooks: {agent_stop: [screen]}", "channel_publish only"},
		{"inbox", `scope: global, hooks: {channel_publish: ["bad@name@"]}`, "version"},
		{"inbox", "publisher: system, period: 1m, " + screen, "publisher: system"},
		{"_system/interrupts/pending", screen, "cannot carry hooks"},
		{"documents/d1/chunks", screen, "cannot carry hooks"},

		{"orders", "scope: tenant, webhooks: [" + strings.Join(nine, ", ") + "]", "at most 8"},
		{"orders", "scope: tenant, webhooks: [{name: CRM}]", "not a webhook name"},
		{"orders", "scope: tenant, webhooks: [{name: crm}, {name: crm}]", "listed twice"},
		{"orders", "scope: tenant, webhooks: [{name: crm, params: {topic: [a]}}]", "string, a number or a boolean"},
		{"orders", "scope: tenant, webhooks: [{name: crm, params: {Topic: a}}]", "not a parameter name"},
		{"orders", "scope: agent, webhooks: [{name: crm}]", "agent-scope channel cannot deliver"},

		// A team's and a workspace's own channels are stored under "_team/"
		// and "_ws/", and a workspace's agent names its own as
		// "@<workspace>/<name>" (RFC HL §2). A yaml channel spelled so would
		// declare, from outside, a name inside them that any agent granted it
		// can read and write.
		{"_team/sdlc/events", "scope: user", team},
		{"_team/x", "scope: user", team},
		{"_ws/ws_1/progress", "scope: tenant", ws},
		{"_ws/x", "scope: tenant", ws},
		{"@sim/progress", "scope: tenant", ws},
		{"@x", "scope: tenant", ws},
	} {
		t.Run(tc.channel+" "+tc.want, func(t *testing.T) {
			refuseYAML(t, yamlDefaults+"channels: { \""+tc.channel+"\": { "+tc.fields+" } }\n", tc.want)
		})
	}
	// Outside the prefixes: a bare word, and "@" not at the start.
	mustLoadYAML(t, yamlDefaults+`channels: { _team: {scope: user}, _ws: {scope: tenant}, ws: {scope: tenant}, "a@b": {scope: tenant} }`)
}

// A _system/ channel is bound only in the operator's config: the same binding
// written at runtime is refused.
func TestValidateChannelWebhooks_SystemChannelBoundOnlyStatically(t *testing.T) {
	ws := []ChannelWebhook{{Name: "ops-pager"}}
	if err := ValidateChannelWebhooks("_system/heartbeat/1m", "global", ws, true); err != nil {
		t.Fatalf("static: %v", err)
	}
	wantError(t, ValidateChannelWebhooks("_system/heartbeat/1m", "global", ws, false), "operator's config")
}

// A binding is checked against the definition it resolves to: send allowed,
// a body sent, every required param given and none undeclared.
func TestCheckChannelWebhookDef_RefusesWhatTheDefinitionCannotTake(t *testing.T) {
	def := func(s string) OutboundWebhook {
		var d OutboundWebhook
		if err := json.Unmarshal([]byte(s), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	crm := `{"url":"https://crm.example.com/hooks/{topic}","params":{"topic":{"in":"path"},"urgency":{"in":"query","required":false}}}`
	ok := ChannelWebhook{Name: "crm", Params: map[string]any{"topic": "orders"}}
	if err := CheckChannelWebhookDef(ok, def(crm)); err != nil {
		t.Fatalf("good binding: %v", err)
	}
	for name, tc := range map[string]struct {
		b    ChannelWebhook
		def  string
		want string
	}{
		"call only":       {ok, `{"url":"https://crm.example.com/hooks/{topic}","modes":["call"],"params":{"topic":{"in":"path"}}}`, "does not allow send"},
		"no body":         {ok, `{"url":"https://crm.example.com/hooks/{topic}","method":"GET","params":{"topic":{"in":"path"}}}`, "sends no body"},
		"required absent": {ChannelWebhook{Name: "crm"}, crm, "params.topic: required"},
		"undeclared":      {ChannelWebhook{Name: "crm", Params: map[string]any{"topic": "o", "extra": "x"}}, crm, `"extra" is not a parameter`},
		"refused value":   {ChannelWebhook{Name: "crm", Params: map[string]any{"topic": "a/b"}}, crm, "path value"},
	} {
		t.Run(name, func(t *testing.T) { wantError(t, CheckChannelWebhookDef(tc.b, def(tc.def)), tc.want) })
	}
}

// A binding decoded from JSON keeps a large integer exact and refuses a key
// it does not know.
func TestChannelWebhook_UnmarshalJSONKeepsNumbersAndRefusesUnknownKeys(t *testing.T) {
	var b ChannelWebhook
	if err := json.Unmarshal([]byte(`{"name":"crm","params":{"id":12345678901234567890}}`), &b); err != nil {
		t.Fatal(err)
	}
	raw, err := b.ParamsJSON()
	if err != nil || string(raw["id"]) != "12345678901234567890" {
		t.Fatalf("id = %s, %v", raw["id"], err)
	}
	wantError(t, json.Unmarshal([]byte(`{"name":"crm","parms":{}}`), &b), `unknown field "parms"`)
}
