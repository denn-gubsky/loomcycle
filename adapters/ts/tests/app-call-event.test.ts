/**
 * app_call: one call a workspace program made through its run (RFC IO). The
 * payload rides `AgentEvent.app_call`.
 */

import { describe, it, expect } from "vitest";
import { makeClient, sseResponse } from "./helpers.js";
import type { AgentEvent, AppCallCount, AppCallInfo, EventType } from "../src/index.js";

describe("app_call event", () => {
  it("yields app_call with the program's call record", async () => {
    const { client } = makeClient([
      sseResponse([
        'event: app_call\ndata: {"type":"app_call","app_call":{"workspace_id":"ws_1","workspace":"game","binding":7,"seq":3,"tool":"Memory","op":"sql_exec","outcome":"refused","code":"app_op_not_granted","duration_ms":12,"request_bytes":40,"result_bytes":90,"input":"{\\"op\\":\\"sql_exec\\"}"}}\n\n',
        'event: app_call\ndata: {"type":"app_call","app_call":{"workspace_id":"ws_1","binding":7,"tool":"","outcome":"unrecorded","duration_ms":0,"request_bytes":0,"result_bytes":0,"unrecorded":[{"tool":"Path","op":"ls","outcome":"ok","count":40}]}}\n\n',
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
    expect(types).toEqual(["app_call", "app_call", "done"]);
    const call: AppCallInfo | undefined = events[0]!.app_call;
    expect(call).toMatchObject({
      workspace_id: "ws_1",
      workspace: "game",
      binding: 7,
      seq: 3,
      tool: "Memory",
      op: "sql_exec",
      outcome: "refused",
      code: "app_op_not_granted",
      duration_ms: 12,
      request_bytes: 40,
      result_bytes: 90,
      input: '{"op":"sql_exec"}',
    });
    expect(call?.result).toBeUndefined();
    const summary: AppCallCount[] | undefined = events[1]!.app_call?.unrecorded;
    expect(events[1]!.app_call?.outcome).toBe("unrecorded");
    expect(summary).toEqual([{ tool: "Path", op: "ls", outcome: "ok", count: 40 }]);
    expect(events[2]!.app_call).toBeUndefined();
  });
});
