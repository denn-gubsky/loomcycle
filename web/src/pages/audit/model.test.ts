import { describe, expect, it } from "vitest";
import { isWarnType, pageInfo, payloadPretty, payloadPreview, rowTime, toRFC3339 } from "./model";

describe("rowTime", () => {
  const now = new Date(2026, 11, 3, 15, 0, 0);
  it("shows seconds for an event from today", () => {
    expect(rowTime(new Date(2026, 11, 3, 9, 5, 7).toISOString(), now)).toBe("09:05:07");
  });
  it("shows the date for an older event", () => {
    expect(rowTime(new Date(2026, 10, 28, 23, 4, 0).toISOString(), now)).toBe("Nov 28 23:04");
  });
  it("passes an unparseable stamp through", () => {
    expect(rowTime("not a time", now)).toBe("not a time");
  });
});

describe("payloadPreview", () => {
  it("cuts long payloads with an ellipsis", () => {
    const p = payloadPreview({ text: "x".repeat(400) }, undefined, 20);
    expect(p).toHaveLength(21);
    expect(p.endsWith("…")).toBe(true);
  });
  it("keeps short payloads whole", () => {
    expect(payloadPreview({ a: 1 })).toBe('{"a":1}');
  });
  it("leaves out the type key when it repeats the event's type", () => {
    expect(payloadPreview({ type: "done", stop_reason: "end_turn" }, "done")).toBe('{"stop_reason":"end_turn"}');
    expect(payloadPreview({ type: "other", a: 1 }, "done")).toBe('{"type":"other","a":1}');
    expect(payloadPreview([{ role: "user" }], "user_input")).toBe('[{"role":"user"}]');
  });
  it("reads an unprintable payload as such", () => {
    const cyclic: Record<string, unknown> = {};
    cyclic.self = cyclic;
    expect(payloadPreview(cyclic)).toBe("(unprintable)");
    expect(payloadPretty(cyclic)).toBe("[object Object]");
  });
  it("gives an empty preview for an undefined payload", () => {
    expect(payloadPreview(undefined)).toBe("");
  });
});

describe("pageInfo", () => {
  it("counts pages and the ends", () => {
    expect(pageInfo(0, 120, 50)).toEqual({ page: 1, pages: 3, hasPrev: false, hasNext: true });
    expect(pageInfo(100, 120, 50)).toEqual({ page: 3, pages: 3, hasPrev: true, hasNext: false });
  });
  it("shows one page when there are no events", () => {
    expect(pageInfo(0, 0, 50)).toEqual({ page: 1, pages: 1, hasPrev: false, hasNext: false });
  });
});

describe("toRFC3339 / isWarnType", () => {
  it("converts a local datetime and drops empty or bad input", () => {
    expect(toRFC3339("")).toBe("");
    expect(toRFC3339("garbage")).toBe("");
    expect(toRFC3339("2026-12-03T10:00")).toBe(new Date(2026, 11, 3, 10, 0).toISOString());
  });
  it("marks error types only", () => {
    expect(isWarnType("error")).toBe(true);
    expect(isWarnType("tool_call")).toBe(false);
  });
});
