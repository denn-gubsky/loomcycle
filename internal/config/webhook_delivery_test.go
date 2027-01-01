package config

import "testing"

// webhookYAML is a config with one enabled inbound webhook, `hook`, that has
// the given fields and an HMAC secret.
func webhookYAML(fields string) string {
	return yamlDefaults + `
webhooks:
  hook: { enabled: true, auth: { kind: hmac, header: X-Sig, signing_secret_env: LOOMCYCLE_S }, ` + fields + ` }
`
}

func TestWebhookDelivery_Loads(t *testing.T) {
	hook := func(t *testing.T, fields string) Webhook {
		t.Helper()
		return mustLoadYAML(t, webhookYAML(fields)).Webhooks["hook"]
	}
	got := hook(t, `delivery: team, team: pr-review, vars: { repo: "$.repository.full_name", pr: "$.pull_request.number" }, payload_mapping: { user_id: "$.sender.login" }`)
	if got.Delivery != "team" || got.Team != "pr-review" || got.Vars["pr"] != "$.pull_request.number" {
		t.Errorf("team webhook = %+v", got)
	}
	if ds := hook(t, "delivery: sync, document_sync: { scope: tenant, under_path: /kb/handbook, direction: pull }").DocumentSync; ds == nil || ds.UnderPath != "/kb/handbook" || ds.Direction != "pull" {
		t.Errorf("sync webhook's document_sync = %+v", ds)
	}
	if got := hook(t, "delivery: spawn, agent: a, user_bearer: $cred:tok").UserBearer; got != "$cred:tok" {
		t.Errorf("user_bearer = %q", got)
	}
	if got := hook(t, "delivery: channel, channel: inbox").Channel; got != "inbox" {
		t.Errorf("channel = %q", got)
	}
}

// As for a schedule, a field the delivery does not read is refused.
func TestWebhookDelivery_Refuses(t *testing.T) {
	const (
		team = "delivery: team, team: pr-review, "
		sync = "delivery: sync, document_sync: { scope: tenant, document_id: d1 }, "
		ws   = "a workspace's own channels" // as on a schedule (RFC HL §2)
	)
	for _, tc := range []struct{ name, fields, want string }{
		{"team without a team", "delivery: team", "requires team"},
		{"team name with a colon", `delivery: team, team: "a:b"`, "invalid character"},
		{"team variable with a dot", team + `vars: {"a.b": "$.x"}`, "must match"},
		{"team variable that is no JSONPath", team + "vars: {repo: repository.full_name}", "not a supported JSONPath"},
		{"team variable with a wildcard", team + `vars: {repo: "$.items[*].name"}`, "not a supported JSONPath"},
		{"team with an agent", team + "agent: a", "forbids `agent`"},
		{"team with a channel", team + "channel: c", "forbids `channel`"},
		{"team with a user tier", team + "user_tier: high", "forbids `user_tier`"},
		{"team with credentials", team + "user_credentials: {k: v}", "forbids credentials"},
		{"team with env credentials", team + "user_credentials_from_env: {k: LOOMCYCLE_K}", "forbids credentials"},
		{"team with a bearer", team + "user_bearer: $cred:tok", "credentials"},
		{"team with metadata", team + "metadata: {k: v}", "forbids `metadata`"},
		{"team with on_complete", team + "on_complete: [{kind: memory.set, scope: agent, key: k}]", "forbids `on_complete`"},
		{"team with a sync response", team + "sync_response: {enabled: true, timeout_ms: 1000}", "forbids `sync_response`"},
		{"team with a mapped goal", team + `payload_mapping: {goal: "$.title"}`, `forbids payload_mapping target "goal"`},
		{"team with a mapped credential", team + `payload_mapping: {user_credentials.gh: "$.token"}`, "forbids payload_mapping target"},
		{"spawn with a team", "delivery: spawn, agent: a, team: pr-review", "forbids `team` and `vars`"},
		{"channel with vars", `delivery: channel, channel: c, vars: {a: "$.a"}`, "forbids `team` and `vars`"},

		{"spawn with a literal bearer", "delivery: spawn, agent: a, user_bearer: abc", "only a stored credential"},
		{"channel with a bearer", "delivery: channel, channel: c, user_bearer: $cred:tok", "forbids `user_bearer`"},

		// A sync takes its target from the definition only.
		{"sync with a payload mapping", sync + `payload_mapping: { user_id: "$.sender.login" }`, "payload_mapping"},
		{"sync of a user's document", "delivery: sync, document_sync: { scope: user, document_id: d1 }", "scope tenant only"},
		{"sync with an agent", sync + "agent: worker", "forbids `agent`"},

		{"channel of a workspace", "delivery: channel, channel: _ws/ws_1/done", ws},
		{"runtime channel of a workspace", "delivery: channel, channel: _ws/ws_1/_runtime", ws},
		{"channel of a workspace by @", `delivery: channel, channel: "@sim/done"`, ws},
		{"on_complete to a workspace's channel", "delivery: spawn, agent: a, on_complete: [{kind: channel.publish, channel: _ws/ws_1/done}]", ws},
	} {
		t.Run(tc.name, func(t *testing.T) { refuseYAML(t, webhookYAML(tc.fields), tc.want) })
	}
}

func TestCheckTriggerUserBearer_TakesOnlyAStoredCredential(t *testing.T) {
	for _, ok := range []string{"", "$cred:hook-token", "$cred:a_b-1"} {
		if err := CheckTriggerUserBearer(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"ghp_literal", "Bearer $cred:x", "$cred:x tail", "${LOOMCYCLE_TOKEN}", "$ghapp:app", "$cred:"} {
		t.Run(bad, func(t *testing.T) { wantError(t, CheckTriggerUserBearer(bad), "only a stored credential") })
	}
}
