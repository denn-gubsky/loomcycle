package mcp

import loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"

func streamWalksToolDescriptor() loommcp.ToolDescriptor {
	return loommcp.ToolDescriptor{
		Name:        "stream_walks",
		Description: "Watch many team walks at once, for a bounded time: every change of a matching walk's own run and of the runs in it, as {events, count}, collected until max_events or timeout_ms. Filter by `labels` (the ones the walks were started with; all must match) and `team`; with no filter it covers every walk you may read. `walks_only` sends the walks' own rows and not their members'. When the runs of a walk that wait for a person change, the walk's own row comes again with `needs_person` (count 0: nobody any more); an event without that field says nothing about it. `gap: true` means events were lost, so call list_walks again. Use it to watch a project; for one walk use stream_user_run_states with walk_id. Do NOT use it to read where the walks stand now: that is list_walks, and an event before this call is not in it. When the session opted into capabilities.loomcycle.runEvents=true, each event arrives as a notifications/loomcycle/run_state notification instead and the response has the count only.",
		InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"labels":     {"type": "object", "additionalProperties": {"type": "string"}, "maxProperties": 8, "description": "Label name to value; a walk must have every one, with exactly that value."},
					"team":       {"type": "string", "description": "Only this team's walks."},
					"walks_only": {"type": "boolean", "description": "Only the walks' own rows. Default false."},
					"tenant":     {"type": "string", "description": "Admin only: one tenant's walks. Ignored for everyone else."},
					"max_events": {"type": "integer", "minimum": 1, "maximum": 1000, "default": 16},
					"timeout_ms": {"type": "integer", "minimum": 100, "maximum": 300000, "default": 30000}
				}
			}`),
	}
}
