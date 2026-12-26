package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A yaml channel's webhooks load with their params, and every shape rule is
// refused at load: too many, a bad or repeated name, a non-literal param, and
// a scope with a stream per user or agent.
func TestChannelWebhooks_ValidatedAtLoad(t *testing.T) {
	cfg, err := loadYAMLString(t, `
channels:
  orders:
    scope: tenant
    webhooks:
      - {name: crm, params: {topic: orders, limit: 3, live: true}}
      - name: audit-sink
  inbox:
    scope: user
    webhooks: [{name: crm, params: {topic: inbox}}]
  _system/heartbeat/1m:
    scope: global
    publisher: system
    period: 1m
    webhooks: [{name: ops-pager}]
`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if ws := cfg.Channels["inbox"].Webhooks; len(ws) != 1 || ws[0].Name != "crm" {
		t.Fatalf("a user-scope channel's webhooks = %+v, want accepted", ws)
	}
	ws := cfg.Channels["orders"].Webhooks
	if len(ws) != 2 || ws[0].Name != "crm" || ws[0].Params["topic"] != "orders" || ws[1].Name != "audit-sink" {
		t.Fatalf("webhooks = %+v", ws)
	}
	raw, err := ws[0].ParamsJSON()
	if err != nil || string(raw["limit"]) != "3" || string(raw["live"]) != "true" || string(raw["topic"]) != `"orders"` {
		t.Fatalf("ParamsJSON = %v, %v", raw, err)
	}

	nine := make([]string, 9)
	for i := range nine {
		nine[i] = fmt.Sprintf("{name: w%d}", i)
	}
	for body, want := range map[string]string{
		"scope: tenant\n    webhooks: [" + strings.Join(nine, ", ") + "]":  "at most 8",
		"scope: tenant\n    webhooks: [{name: CRM}]":                       "not a webhook name",
		"scope: tenant\n    webhooks: [{name: crm}, {name: crm}]":          "listed twice",
		"scope: tenant\n    webhooks: [{name: crm, params: {topic: [a]}}]": "string, a number or a boolean",
		"scope: tenant\n    webhooks: [{name: crm, params: {Topic: a}}]":   "not a parameter name",
		"scope: agent\n    webhooks: [{name: crm}]":                        "agent-scope channel cannot deliver",
	} {
		if _, err := loadYAMLString(t, "channels:\n  orders:\n    "+body+"\n"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", body, err, want)
		}
	}
}

// A _system/ channel is bound only in the operator's config: the same binding
// written at runtime is refused.
func TestValidateChannelWebhooks_SystemChannelBoundOnlyStatically(t *testing.T) {
	ws := []ChannelWebhook{{Name: "ops-pager"}}
	if err := ValidateChannelWebhooks("_system/heartbeat/1m", "global", ws, true); err != nil {
		t.Fatalf("static: %v", err)
	}
	if err := ValidateChannelWebhooks("_system/heartbeat/1m", "global", ws, false); err == nil || !strings.Contains(err.Error(), "operator's config") {
		t.Fatalf("runtime: err = %v, want refused", err)
	}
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
		if err := CheckChannelWebhookDef(tc.b, def(tc.def)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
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
	if err := json.Unmarshal([]byte(`{"name":"crm","parms":{}}`), &b); err == nil {
		t.Fatal("unknown key accepted")
	}
}
