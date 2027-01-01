package config

import (
	"strings"
	"testing"
)

// scheduleYAML is a config with one scheduled run, `tick`, that fires daily
// and has the given fields.
func scheduleYAML(fields string) string {
	return yamlDefaults + `
agents: { worker: { provider: anthropic, model: x } }
channels: { wave-in: { scope: global } }
scheduled_runs:
  tick: { schedule: "0 3 * * *", ` + fields + ` }
`
}

// A channel tick needs a channel and no agent, a team tick a team and its
// literal variables, a sync tick (RFC IC P4) its document target.
func TestScheduleDelivery_Loads(t *testing.T) {
	tick := func(t *testing.T, fields string) ScheduledRun {
		t.Helper()
		return mustLoadYAML(t, scheduleYAML(fields)).ScheduledRuns["tick"]
	}
	if got := tick(t, "delivery: channel, channel: wave-in, metadata: { batch: nightly }, enabled: true"); got.Delivery != "channel" || got.Channel != "wave-in" || got.Agent != "" {
		t.Errorf("channel tick = %+v", got)
	}
	got := tick(t, `delivery: team, team: weekly-report, vars: { repo: loomcycle, user: u-42 }, input: "the week's digest", enabled: true`)
	if got.Delivery != "team" || got.Team != "weekly-report" || got.Input != "the week's digest" || got.Vars["repo"] != "loomcycle" || got.Vars["user"] != "u-42" {
		t.Errorf("team tick = %+v", got)
	}
	if ds := tick(t, "delivery: sync, document_sync: { scope: tenant, under_path: /kb/handbook, direction: both }").DocumentSync; ds == nil || ds.UnderPath != "/kb/handbook" || ds.Direction != "both" {
		t.Errorf("sync tick's document_sync = %+v", ds)
	}
	if got := tick(t, "agent: worker, concurrency_policy: replace, user_bearer: $cred:tok, enabled: true"); got.ConcurrencyPolicy != "replace" || got.UserBearer != "$cred:tok" {
		t.Errorf("run = %+v", got)
	}
}

// A field the delivery does not read is refused, not ignored: each is a
// setting the operator would otherwise believe they had made. What can never
// work fails at boot, where the operator is looking, not on the first fire.
func TestScheduleDelivery_Refuses(t *testing.T) {
	const (
		channel  = "delivery: channel, channel: wave-in, "
		team     = "delivery: team, team: weekly, "
		sync     = "delivery: sync, document_sync: { scope: tenant, document_id: d1 }, "
		prompt   = "prompt: [{role: user, content: [{type: trusted-text, text: go}]}]"
		complete = "on_complete: [{kind: memory.set, scope: agent, key: k}]"
		teamOnly = "forbids `team`, `vars` and `input`"
	)
	for _, tc := range []struct{ name, fields, want string }{
		{"unknown delivery", "delivery: carrier-pigeon, channel: wave-in", "unknown delivery"},
		{"run without an agent", prompt, "agent is required"},
		{"run with a channel", "agent: worker, channel: wave-in, " + prompt, "forbids `channel`"},
		{"run with a team", "agent: worker, team: weekly", teamOnly},
		{"run with vars", "agent: worker, vars: {repo: x}", teamOnly},
		{"run with input", "agent: worker, input: hello", teamOnly},
		{"run with a sync target", "agent: worker, document_sync: { scope: tenant, document_id: d1 }", "read only by delivery: sync"},
		{"run with a literal bearer", "agent: worker, user_bearer: abc", "only a stored credential"},
		{"run with an unknown overlap policy", "agent: worker, concurrency_policy: queue", "unknown concurrency_policy"},

		{"channel tick without a channel", "delivery: channel", "requires `channel`"},
		{"channel tick with an agent", channel + "agent: worker", "forbids `agent`"},
		{"channel tick with a prompt", channel + prompt, "forbids `prompt`"},
		{"channel tick with on_complete", channel + complete, "forbids `on_complete`"},
		{"channel tick with credentials", channel + "required_credentials: [jobs]", "forbids credentials"},
		{"channel tick with env credentials", channel + "user_credentials_from_env: {jobs: LOOMCYCLE_JOBS_TOKEN}", "forbids credentials"},
		{"channel tick with a bearer", channel + "user_bearer: $cred:tok", "forbids credentials"},
		{"channel tick with a team", channel + "team: weekly", teamOnly},
		// It starts nothing that could overlap.
		{"channel tick with an overlap policy", channel + "concurrency_policy: allow", "delivery=channel forbids concurrency_policy"},

		{"team tick without a team", "delivery: team", "requires team"},
		{"team name with a slash", "delivery: team, team: ops/weekly", "invalid character"},
		{"team variable with a dot", team + `vars: {"a.b": x}`, "must match"},
		{"team variable holding a placeholder", team + `vars: {repo: "{{thread.output}}"}`, "{{ or }}"},
		{"team variable over the size bound", team + "vars: {repo: " + strings.Repeat("x", 4097) + "}", "more than the maximum"},
		{"team tick with an agent", team + "agent: worker", "forbids `agent`"},
		{"team tick with a channel", team + "channel: wave-in", "forbids `channel`"},
		{"team tick with a prompt", team + prompt, "forbids `prompt`"},
		{"team tick with on_complete", team + complete, "forbids `on_complete`"},
		{"team tick with credentials", team + "required_credentials: [jobs]", "forbids credentials"},
		{"team tick with env credentials", team + "user_credentials_from_env: {jobs: LOOMCYCLE_JOBS_TOKEN}", "forbids credentials"},
		{"team tick with a bearer", team + "user_bearer: $cred:tok", "forbids credentials"},
		{"team tick with metadata", team + "metadata: {batch: nightly}", "forbids `metadata`"},

		{"sync tick without a target", "delivery: sync", "requires document_sync"},
		{"sync tick with two targets", "delivery: sync, document_sync: { scope: tenant, document_id: d1, under_path: /kb }", "exactly one"},
		{"sync tick of the agent scope", "delivery: sync, document_sync: { scope: agent, document_id: d1 }", "tenant or user"},
		{"sync tick of no user", "delivery: sync, document_sync: { scope: user, document_id: d1 }", "requires `user_id`"},
		{"sync tick in no direction", "delivery: sync, document_sync: { scope: tenant, document_id: d1, direction: sideways }", "pull, push or both"},
		{"sync tick with an agent", sync + "agent: worker", "forbids `agent`"},
		{"sync tick with an overlap policy", sync + "concurrency_policy: allow", "forbids concurrency_policy"},

		// RFC HL §2: a workspace's own channel ("_ws/<id>/<name>", or the "@"
		// its agent writes). ChannelWriteDef answers a stored workspace name
		// with the zero definition, so the refusal is at authoring.
		{"channel tick to a workspace's channel", "delivery: channel, channel: _ws/ws_1/done", "a workspace's own channels"},
		{"on_complete to a workspace's channel", "agent: worker, user_id: alice, on_complete: [{kind: channel.publish, channel: \"@sim/done\"}], " + prompt, "a workspace's own channels"},
	} {
		t.Run(tc.name, func(t *testing.T) { refuseYAML(t, scheduleYAML(tc.fields), tc.want) })
	}
}
