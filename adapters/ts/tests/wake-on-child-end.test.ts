import { describe, expect, it } from "vitest";
import { jsonResponse, makeClient, sseResponse } from "./helpers.js";

// RFC IA: wake_on_child_end rides beside interactive on every path that
// starts or retunes a run, and the children_note payload carries `wake`.

const done = () => sseResponse(['event: done\ndata: {"type":"done"}\n\n']);
const bodyOf = (fetchMock: { mock: { calls: unknown[][] } }, i: number) =>
  JSON.parse((fetchMock.mock.calls[i]![1] as RequestInit).body as string);

describe("wake_on_child_end", () => {
  it("a run and a continuation send it when set and omit it otherwise", async () => {
    const { client, fetchMock } = makeClient([done(), done(), done()]);
    for await (const _ of client.runStreaming({ agent: "a", segments: [], interactive: true, wakeOnChildEnd: true })) void _;
    expect(bodyOf(fetchMock, 0).wake_on_child_end).toBe(true);
    for await (const _ of client.continueSession({ sessionId: "s1", segments: [], wakeOnChildEnd: true })) void _;
    expect(bodyOf(fetchMock, 1).wake_on_child_end).toBe(true);
    for await (const _ of client.runStreaming({ agent: "a", segments: [] })) void _;
    expect("wake_on_child_end" in bodyOf(fetchMock, 2)).toBe(false);
  });

  it("a retune and a steered turn carry it, false included", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ run_id: "r_1", retuned: true }),
      jsonResponse({ run_id: "r_1", delivered: true }),
    ]);
    await client.retuneRun("r_1", { wakeOnChildEnd: true, interactiveTtlSeconds: 0 });
    expect(bodyOf(fetchMock, 0).wake_on_child_end).toBe(true);
    expect(bodyOf(fetchMock, 0).interactive_ttl_seconds).toBe(0);
    await client.sendRunInput("r_1", "go on", { overrides: { wakeOnChildEnd: false } });
    expect(bodyOf(fetchMock, 1).overrides.wake_on_child_end).toBe(false);
  });

  it("the children_note that ended a park reads as a wake", async () => {
    const { client } = makeClient([
      sseResponse([
        'event: children_note\ndata: {"type":"children_note","children_note":{"text":"done","child_run_ids":["r_2"],"wake":true}}\n\n',
        'event: done\ndata: {"type":"done"}\n\n',
      ]),
    ]);
    const seen: boolean[] = [];
    for await (const ev of client.runStreaming({ agent: "a", segments: [], interactive: true, wakeOnChildEnd: true })) {
      if (ev.type === "children_note") seen.push(ev.children_note?.wake === true);
    }
    expect(seen).toEqual([true]);
  });
});
