import { describe, expect, it } from "vitest";
import { buildState, makeT } from "@loomcycle/i18n";
import type { AppCallEventInfo, TranscriptEvent } from "../api";
import { formatLine } from "../components/TerminalTranscript";
import { NAMESPACE } from "../i18n/en";
import { runs } from "../i18n/en/runs";
import ru from "../i18n/locales/ru";
import uk from "../i18n/locales/uk";
import { appCallCounts, appCallDetail, appCallGroupLine, appCallLine, groupAppCalls, limitWhen, limitWho } from "./appCall";

function call(over: Partial<AppCallEventInfo> = {}): AppCallEventInfo {
  return {
    workspace_id: "ws_1",
    workspace: "report",
    binding: 1,
    seq: 1,
    tool: "Document",
    op: "get_document",
    outcome: "ok",
    duration_ms: 12,
    request_bytes: 40,
    result_bytes: 2048,
    ...over,
  };
}

function appEvent(seq: number, a: AppCallEventInfo): TranscriptEvent {
  return { seq, run_id: "run-1", ts_ns: 0, type: "app_call", event: { type: "app_call", app_call: a } };
}

function textEvent(seq: number): TranscriptEvent {
  return { seq, run_id: "run-1", ts_ns: 0, type: "text", event: { type: "text", text: "hi" } };
}

describe("groupAppCalls", () => {
  it("folds adjacent calls of one binding into one row, in order", () => {
    const out = groupAppCalls([
      appEvent(1, call({ seq: 1 })),
      appEvent(2, call({ seq: 2, tool: "Memory", op: "sql_query" })),
      appEvent(3, call({ seq: 3 })),
    ]);
    expect(out).toHaveLength(1);
    expect(out[0].seq).toBe(1);
    expect(out[0].event?.app_calls?.map((c) => c.seq)).toEqual([1, 2, 3]);
  });

  it("keeps another workspace's or another binding's calls in a row of their own", () => {
    const out = groupAppCalls([
      appEvent(1, call()),
      appEvent(2, call({ workspace_id: "ws_2", workspace: "sim" })),
      appEvent(3, call({ workspace_id: "ws_2", workspace: "sim", binding: 2 })),
    ]);
    expect(out).toHaveLength(3);
    expect(out.every((e) => e.event?.app_calls === undefined)).toBe(true);
  });

  it("ends a group at any other event, so the order of the run is kept", () => {
    const out = groupAppCalls([appEvent(1, call()), textEvent(2), appEvent(3, call({ seq: 2 }))]);
    expect(out.map((e) => e.seq)).toEqual([1, 2, 3]);
  });
});

describe("app_call lines", () => {
  it("names the tool, the grant name, the outcome and the time", () => {
    expect(appCallLine(call())).toBe("⇄ #1 Document get_document · ok · 12 ms");
    expect(appCallLine(call({ outcome: "refused", code: "app_op_not_granted", seq: undefined }))).toBe(
      "⇄ Document get_document · refused app_op_not_granted · 12 ms",
    );
  });

  it("counts a summary record's unrecorded calls", () => {
    const a = call({
      tool: "",
      op: undefined,
      outcome: "unrecorded",
      unrecorded: [
        { tool: "Memory", op: "get", outcome: "ok", count: 100 },
        { tool: "Path", op: "ls", outcome: "refused", code: "rate_limited", count: 20 },
      ],
    });
    expect(appCallLine(a)).toBe("⇄ 120 calls not recorded one by one");
  });

  it("folds a group under its workspace with its refusals and failures", () => {
    const calls = [call(), call({ seq: 2, outcome: "refused", code: "app_budget_exhausted" }), call({ seq: 3, outcome: "error", code: "app_call_failed" })];
    expect(appCallGroupLine(calls)).toBe("⇄ workspace report: 3 program calls (1 refused, 1 failed)");
    expect(appCallGroupLine([call(), call({ seq: 2 })])).toBe("⇄ workspace report: 2 program calls");
  });

  it("is a folded terminal line listing each call when opened, red only for a lone failure", () => {
    const [grouped] = groupAppCalls([appEvent(1, call()), appEvent(2, call({ seq: 2, outcome: "refused", code: "binding_ended" }))]);
    const l = formatLine(grouped);
    expect(l.cls).toBe("tl-tool");
    expect(l.collapsible).toBe(true);
    expect(l.payload).toBe("⇄ workspace report: 2 program calls (1 refused, 0 failed)");
    expect(l.full).toContain("⇄ #2 Document get_document · refused binding_ended · 12 ms");

    const lone = formatLine(appEvent(3, call({ outcome: "refused", code: "app_op_forbidden", input: '{"op":"x"}' })));
    expect(lone.cls).toBe("tl-error");
    expect(lone.defaultOpen).toBe(true);
    expect(lone.full).toContain('input: {"op":"x"}');
  });

  it("speaks the page's language", () => {
    const tRu = makeT(buildState({ locale: "ru", catalogs: [ru] }), NAMESPACE, runs);
    const tUk = makeT(buildState({ locale: "uk", catalogs: [uk] }), NAMESPACE, runs);
    const three = [call(), call({ seq: 2 }), call({ seq: 3 })];
    expect(appCallGroupLine(three, tRu)).toBe("⇄ рабочая область report: 3 вызова программы");
    expect(appCallGroupLine(three, tUk)).toBe("⇄ робоча область report: 3 виклики програми");
    expect(appCallDetail([call({ input: "{}" })], tRu)).toBe(
      ["рабочая область: report (ws_1, привязка 1)", "⇄ #1 Document get_document · готово · 12 мс · 40 B → 2.0 KiB", "вход: {}"].join("\n"),
    );
    expect(limitWhen({ scope: "app_binding", severity: "soft", window: "binding", used: 1, limit: 2 }, tUk)).toBe(
      "на цій прив’язці",
    );
  });

  it("writes the binding and the milliseconds without digit grouping, as ids and raw times", () => {
    const tRu = makeT(buildState({ locale: "ru", catalogs: [ru] }), NAMESPACE, runs);
    const detail = appCallDetail([call({ binding: 12345, duration_ms: 54321 })], tRu);
    expect(detail).toContain("привязка 12345)");
    expect(detail).toContain("· 54321 мс ·");
  });
});

describe("a summary record in a group", () => {
  const summary = call({
    seq: undefined,
    tool: "",
    op: undefined,
    outcome: "unrecorded",
    unrecorded: [
      { tool: "Memory", op: "get", outcome: "ok", count: 100 },
      { tool: "Path", op: "ls", outcome: "refused", code: "rate_limited", count: 20 },
      { tool: "File", op: "extract", outcome: "error", code: "app_call_failed", count: 3 },
    ],
  });

  it("counts the calls it stands for by their own outcomes, not as one call", () => {
    expect(appCallCounts([call(), summary])).toEqual({ total: 124, refused: 20, failed: 3 });
  });

  it("folds into its binding's group with those counts", () => {
    const [grouped] = groupAppCalls([appEvent(1, call()), appEvent(2, summary)]);
    expect(grouped.event?.app_calls).toHaveLength(2);
    expect(formatLine(grouped).payload).toBe("⇄ workspace report: 124 program calls (20 refused, 3 failed)");
  });
});

describe("a workspace program's budget limit", () => {
  const li = { scope: "app_binding", scope_id: "ws_1#2", severity: "soft", window: "binding", used: 1_600_000, limit: 2_000_000 };

  it("is named for the program, on its binding", () => {
    expect(limitWho(li)).toBe("the workspace program on ws_1#2");
    expect(limitWhen(li)).toBe("on this binding");
    const l = formatLine({ seq: 9, run_id: "run-1", ts_ns: 0, type: "limit", event: { type: "limit", limit: li } });
    expect(l.payload).toBe("⚠ token budget (soft): the workspace program on ws_1#2 used 1,600,000/2,000,000 on this binding");
  });

  it("leaves the tenant and user limits as they were", () => {
    const month = { scope: "user", scope_id: "ada", severity: "hard", window: "month", used: 1, limit: 2 };
    expect(limitWho(month)).toBe("user ada");
    expect(limitWhen(month)).toBe("this month");
  });
});
