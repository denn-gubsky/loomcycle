/**
 * workspace_lost / workspace_ready: a workspace the run owns was lost (its
 * worker went away) or is ready again, page or not. The payload rides
 * `AgentEvent.workspace_state`.
 */

import { describe, it, expect } from "vitest";
import { makeClient, sseResponse } from "./helpers.js";
import type { AgentEvent, EventType, WorkspaceStateInfo } from "../src/index.js";

describe("workspace state events", () => {
  it("yields workspace_lost and workspace_ready with their workspace and pages", async () => {
    const { client } = makeClient([
      sseResponse([
        'event: workspace_lost\ndata: {"type":"workspace_lost","workspace_state":{"workspace":"game","surfaces":[{"exposure_id":"x1","page_kept":true},{"exposure_id":"x2","page_kept":false}]}}\n\n',
        'event: workspace_ready\ndata: {"type":"workspace_ready","workspace_state":{"workspace":"game","surfaces":[{"exposure_id":"x1","page_kept":true}]}}\n\n',
        'event: done\ndata: {"type":"done","stop_reason":"end_turn"}\n\n',
      ]),
    ]);
    const events: AgentEvent[] = [];
    for await (const ev of client.runStreaming({
      agent: "builder",
      segments: [{ role: "user", content: [{ type: "trusted-text", text: "go" }] }],
    })) {
      events.push(ev);
    }
    const types: EventType[] = events.map((e) => e.type);
    expect(types).toEqual(["workspace_lost", "workspace_ready", "done"]);
    const lost: WorkspaceStateInfo | undefined = events[0]!.workspace_state;
    expect(lost?.workspace).toBe("game");
    expect(lost?.surfaces?.map((s) => [s.exposure_id, s.page_kept])).toEqual([
      ["x1", true],
      ["x2", false],
    ]);
    expect(events[1]!.workspace_state?.surfaces?.[0]?.page_kept).toBe(true);
    expect(events[2]!.workspace_state).toBeUndefined();
  });
});
