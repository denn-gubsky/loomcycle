import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { AnswerForm, groupInterrupts } from "./InterruptInbox";
import type { InterruptRow } from "../api";

const row = (over: Partial<InterruptRow>): InterruptRow => ({
  interrupt_id: "intr_1",
  run_id: "run-1",
  kind: "question",
  status: "pending",
  question: "Proceed?",
  options: ["Yes", "No"],
  priority: "normal",
  created_at: "2026-11-27T12:00:00Z",
  ...over,
});

const render = (r: InterruptRow) => renderToStaticMarkup(createElement(AnswerForm, { row: r, onResolved: () => {} }));

describe("AnswerForm", () => {
  it("offers an Other answer box beside the options when the question allows one (RFC HG)", () => {
    const html = render(row({ allow_other: true }));
    expect(html).toContain(">Yes</button>");
    expect(html).toContain('aria-label="Other answer"');
    expect(html).toContain('maxLength="4000"');
  });

  it("offers only the options when the question does not allow another answer", () => {
    const html = render(row({}));
    expect(html).toContain(">Yes</button>");
    expect(html).not.toContain("Other answer");
  });

  it("asks for free text when the question has no options", () => {
    expect(render(row({ options: [] }))).toContain("Type your answer…");
  });
});

describe("groupInterrupts", () => {
  it("orders sections by priority and each section oldest first", () => {
    const g = groupInterrupts([
      row({ interrupt_id: "a", priority: "low", created_at: "2026-11-27T12:00:00Z" }),
      row({ interrupt_id: "b", priority: "high", created_at: "2026-11-27T12:05:00Z" }),
      row({ interrupt_id: "c", priority: "high", created_at: "2026-11-27T12:01:00Z" }),
      row({ interrupt_id: "d", priority: "normal" }),
      row({ interrupt_id: "e", priority: "custom" }),
    ]);
    expect(g.map((x) => x.priority)).toEqual(["high", "normal", "low", "custom"]);
    expect(g[0]!.rows.map((r) => r.interrupt_id)).toEqual(["c", "b"]);
  });
});
