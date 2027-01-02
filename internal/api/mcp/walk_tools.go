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

func listWalkStepsToolDescriptor() loommcp.ToolDescriptor {
	return loommcp.ToolDescriptor{
		Name:        "list_walk_steps",
		Description: "Read what happened at each step of ONE team walk, in the order the steps ended, while it runs and after it has ended. Takes `walk_id`, the run_id of the walk itself. Each step has its `state`, its `outcome` (done, failed, cancelled, skipped, running or unfinished), the transition it left on (`edge`) and where it led (`next`), and `members`: the runs it started, each with its `answer` (cut at 16 KiB; get_run has it whole) and, when it was held for review, the `verdicts` on it with the reviewer's feedback. `recorded` says whether the record is complete: `partial` has a step without an end, `none` is a walk from a server that kept no steps. A page ends early when its texts reach 1 MiB, so go on until `next_cursor` is empty; ask for a small `limit` when the answers are long. `content: withheld` means you may see the steps but not what was said, and `by_withheld` that you are not told who ruled. Do NOT use it to find a walk (list_walks), to list every run below one, sub-agents included (list_runs with walk_id), or to wait for its end (get_run, stream_walks).",
		InputSchema: rawJSON(`{
				"type": "object",
				"required": ["walk_id"],
				"properties": {
					"walk_id": {"type": "string", "description": "The walk's own run_id."},
					"limit":   {"type": "integer", "minimum": 1, "maximum": 200, "description": "Steps per page, default 50."},
					"cursor":  {"type": "string", "description": "The next_cursor of the previous page."}
				}
			}`),
	}
}
