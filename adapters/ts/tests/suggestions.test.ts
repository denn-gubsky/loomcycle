// adapters/ts/tests/suggestions.test.ts — RFC IS: the suggested next message.
// The per-run block on a run, a continuation and a configured run, the two
// input flags, the prompt_suggestion event, and InteractiveSession's
// tracking of the current suggestion.

import { describe, expect, it } from "vitest";

import { jsonResponse, makeClient, sseResponse } from "./helpers.js";

const segments = [{ role: "user" as const, content: [{ type: "trusted-text" as const, text: "hi" }] }];
const done = () => sseResponse(['event: done\ndata: {"type":"done","stop_reason":"end_turn"}\n\n']);

describe("per-run suggestions", () => {
  it("a run, a continuation and a configured run carry suggestions; omitted when unset", async () => {
    const { client, fetchMock } = makeClient([done(), done(), done(), jsonResponse({ run_id: "r1" })]);
    for await (const _ of client.runStreaming({ agent: "chat", segments, suggestions: { enabled: false, max_words: 6 } })) {
      void _;
    }
    for await (const _ of client.continueSession({ sessionId: "s1", segments, suggestions: { max_words: 20 } })) {
      void _;
    }
    for await (const _ of client.runStreaming({ agent: "chat", segments })) {
      void _;
    }
    await client.createConfiguredRun({ agent: "chat", segments, interactive: true, suggestions: { enabled: true } });
    const body = (i: number) => JSON.parse(fetchMock.mock.calls[i]![1]!.body as string);
    expect(body(0).suggestions).toEqual({ enabled: false, max_words: 6 });
    expect(body(1).suggestions).toEqual({ max_words: 20 });
    expect("suggestions" in body(2)).toBe(false);
    expect(body(3).suggestions).toEqual({ enabled: true });
  });
});

describe("sendRunInput suggestion flags", () => {
  it("sends suggestion_used and skip_suggestion only when set", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ run_id: "r1", delivered: true }),
      jsonResponse({ run_id: "r1", delivered: true }),
    ]);
    await client.sendRunInput("r1", "Run the tests now", { suggestionUsed: true, skipSuggestion: true });
    await client.sendRunInput("r1", "something else");
    const body = (i: number) => JSON.parse(fetchMock.mock.calls[i]![1]!.body as string);
    expect(body(0)).toEqual({ text: "Run the tests now", suggestion_used: true, skip_suggestion: true });
    expect(body(1)).toEqual({ text: "something else" });
  });
});

describe("InteractiveSession suggestion", () => {
  it("keeps the run parked on a suggestion, reports it taken, and clears it on send", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse([
        'event: agent\ndata: {"agent_id":"a1","run_id":"r1","session_id":"s1"}\n\n',
        'event: awaiting_input\ndata: {"type":"awaiting_input","awaiting_input":{"since_turn":0}}\n\n',
        'event: prompt_suggestion\ndata: {"type":"prompt_suggestion","prompt_suggestion":{"text":"Run the tests now","since_turn":0}}\n\n',
      ]),
      jsonResponse({ run_id: "r1", delivered: true }),
      jsonResponse({ run_id: "r1", delivered: true }),
    ]);
    const session = client.interactiveSession({ agent: "chat", segments });
    for await (const ev of session.events()) {
      if (ev.type === "prompt_suggestion") {
        expect(ev.prompt_suggestion).toEqual({ text: "Run the tests now", since_turn: 0 });
        break;
      }
    }
    expect(session.awaitingInput).toBe(true);
    expect(session.suggestion).toBe("Run the tests now");

    await session.send("Run the tests now");
    expect(session.suggestion).toBe("");
    expect(JSON.parse(fetchMock.mock.calls[1]![1]!.body as string)).toEqual({
      text: "Run the tests now",
      suggestion_used: true,
    });

    // With no suggestion shown, nothing is reported taken.
    await session.send("Run the tests now", { skipSuggestion: true });
    expect(JSON.parse(fetchMock.mock.calls[2]![1]!.body as string)).toEqual({
      text: "Run the tests now",
      skip_suggestion: true,
    });
  });

  it("clears the suggestion on the next activity", async () => {
    const { client } = makeClient([
      sseResponse([
        'event: awaiting_input\ndata: {"type":"awaiting_input"}\n\n',
        'event: prompt_suggestion\ndata: {"type":"prompt_suggestion","prompt_suggestion":{"text":"Deploy it","since_turn":1}}\n\n',
        'event: text\ndata: {"type":"text","text":"woken"}\n\n',
      ]),
    ]);
    const session = client.interactiveSession({ agent: "chat", segments });
    const seen: string[] = [];
    for await (const ev of session.events()) {
      seen.push(`${ev.type}:${session.suggestion}`);
    }
    expect(seen).toEqual(["awaiting_input:", "prompt_suggestion:Deploy it", "text:"]);
    expect(session.awaitingInput).toBe(false);
  });
});
