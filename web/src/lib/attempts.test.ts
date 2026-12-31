import { describe, expect, it } from "vitest";
import type { TranscriptEvent } from "../api";
import { withoutVoidedAttempts } from "./attempts";
import { streamingEstimate } from "./runMetrics";

let seq = 0;
const row = (event: TranscriptEvent["event"] & { type: string }, ms = 0): TranscriptEvent =>
  ({ seq: ++seq, ts_ns: ms * 1_000_000, type: event.type, event }) as TranscriptEvent;
const text = (t: string, ms = 0) => row({ type: "text", text: t }, ms);
const retry = (discards: boolean) => row({ type: "retry", retry: { provider: "p", attempt: 1, discards_attempt: discards } });
const shown = (rows: TranscriptEvent[]) =>
  withoutVoidedAttempts(rows).filter((r) => r.type === "text").map((r) => r.event?.text).join("");

describe("withoutVoidedAttempts", () => {
  it("leaves out what a broken call had streamed, and only that", () => {
    expect(shown([text("one "), row({ type: "usage" }), text("tw"), retry(true), text("two")])).toBe("one two");
  });
  it("reads a fallback the same way", () => {
    const fb = row({ type: "provider_fallback", fallback: { discards_attempt: true } });
    expect(shown([text("par"), fb, text("whole")])).toBe("whole");
  });
  it("keeps the text before a retry that discards nothing", () => {
    expect(shown([text("one "), retry(false), text("two")])).toBe("one two");
  });
  it("drops the tool call too, and keeps a row that arrived mid-stream", () => {
    const rows = [
      row({ type: "tool_call", tool_use: { id: "a", name: "Read", input: {} } }),
      row({ type: "limit" }),
      retry(true),
    ];
    expect(withoutVoidedAttempts(rows).map((r) => r.type)).toEqual(["limit", "retry"]);
  });
});

describe("streamingEstimate", () => {
  it("starts over when a call is sent again", () => {
    expect(streamingEstimate([text("a", 0), text("x".repeat(400), 1000), retry(true)])).toBe(0);
  });
});
