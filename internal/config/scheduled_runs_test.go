package config

import "testing"

func TestLoad_ScheduledRunTemplate(t *testing.T) {
	got := mustLoadYAML(t, yamlDefaults+`agents: { batch: { model: x } }
scheduled_runs:
  template:
    agent: batch
    prompt: [{ role: user, content: [{ type: trusted-text, text: go }] }]
    user_tier_schedules: { low: "0 6 1,11,21 * *", high: "0 6 * * *" }
    required_credentials: [jobs, slack]
    enabled: true
`).ScheduledRuns["template"]
	if got.Agent != "batch" || got.UserTierSchedules["low"] != "0 6 1,11,21 * *" || got.UserTierSchedules["high"] != "0 6 * * *" {
		t.Errorf("template = %+v", got)
	}
}

func TestValidate_ScheduledRuns(t *testing.T) {
	hook := func(h string) string { return `schedule: "0 6 * * *", on_complete: [` + h + `]` }
	for _, c := range []struct{ name, fields, want string }{
		{"an invalid cron", `schedule: "not a cron"`, "invalid cron expression"},
		{"one schedule and one per tier", `schedule: "0 6 * * *", user_tier_schedules: { low: "0 6 * * *" }`, "cannot set both"},
		{"an unknown hook kind", hook("{ kind: http.post, channel: done }"), "unknown kind"},
		{"channel.publish with no channel", hook("{ kind: channel.publish }"), "channel required for channel.publish"},
		{"mcp.call with no tool", hook("{ kind: mcp.call, server: slack }"), "server + tool required for mcp.call"},
		{"memory.set with no key", hook("{ kind: memory.set, scope: agent }"), "scope + key required for memory.set"},
		// RFC HR D17: on another kind include_result would load and do nothing.
		{"include_result on channel.publish", hook("{ kind: channel.publish, channel: done, include_result: true }"), ""},
		{"include_result on memory.set", hook("{ kind: memory.set, scope: agent, key: k, include_result: true }"), "include_result is only valid on kind channel.publish"},
		{"include_result on mcp.call", hook("{ kind: mcp.call, server: s, tool: t, include_result: true }"), "include_result is only valid on kind channel.publish"},
	} {
		t.Run(c.name, func(t *testing.T) {
			checkYAML(t, yamlDefaults+`agents: { demo: { model: x } }
channels: { done: { scope: global } }
scheduled_runs:
  s: { agent: demo, user_id: alice, prompt: [{ role: user, content: [{ type: trusted-text, text: go }] }], `+c.fields+" }\n", c.want)
		})
	}
	refuseYAML(t, yamlDefaults+"scheduled_runs: { s: { agent: ghost, schedule: \"0 6 * * *\", user_id: alice } }\n", `agent "ghost" not declared`)
}

// The webhook side of the same rule, through the check the yaml load and the
// WebhookDef tool share.
func TestCheckOnCompleteChannels_RefusesIncludeResultOffChannelPublish(t *testing.T) {
	if err := CheckOnCompleteChannels([]ScheduledRunHook{{Kind: "channel.publish", Channel: "done", IncludeResult: true}}); err != nil {
		t.Errorf("channel.publish with include_result: %v", err)
	}
	err := CheckOnCompleteChannels([]ScheduledRunHook{
		{Kind: "channel.publish", Channel: "done"},
		{Kind: "memory.set", Scope: "agent", Key: "k", IncludeResult: true},
	})
	wantError(t, err, "on_complete[1]: include_result is only valid on kind channel.publish")
}
