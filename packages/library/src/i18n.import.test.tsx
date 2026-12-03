// @vitest-environment happy-dom
// The Claude Code import modal in the pseudo-locale, walked from the source step
// through the preview to the results. Text left in plain English skipped the
// catalog — the modal's own text and what the parser and the preview report.
import { act } from "react";
import { describe, expect, it } from "vitest";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import Library from "./Library";
import { FIXTURE_TEXT, click, pseudoProps, render, settle, stubDataLayer } from "./i18n/testkit";
import { importText, parseMcpJson } from "./lib/claudeImport";
import type { LibraryDataLayer } from "./lib/dataLayer";

// An mcp.json with something for every report: a registries block, a server that
// is not an object, an http server with an env reference over an existing name
// (jobs, so a fork), a stdio server (blocked: dynamic stdio is off), and one
// whose name needs sanitizing.
const MCP_JSON = JSON.stringify({
  registries: {},
  mcpServers: {
    bad: 1,
    jobs: { url: "https://example.test/mcp", headers: { Authorization: "Bearer ${TOKEN}" } },
    local: { command: "npx", args: ["-y", "srv"] },
    "web search": { url: "https://example.test/search" },
  },
});

// The JSON parser's own message for "{not-json": data, shown as it is.
const JSON_DETAIL = (() => {
  try {
    JSON.parse("{not-json");
  } catch (e) {
    return (e as Error).message;
  }
  return "";
})();

// Data the walk shows as it is: names, identifiers, env var names, the kinds
// and transports in their pills, and the messages of the parser and the server.
const ALLOW: ReadonlyArray<string | RegExp> = [
  JSON_DETAIL, "summarize!", "web search", "web-search", "LOOMCYCLE_TOKEN", "server-said-no", "bad", "local",
  /^(skill|mcp-server|http|streamable-http|stdio)$/,
  ...FIXTURE_TEXT,
];
// Only the modal: the panel behind it is the browse test's. What the operator
// typed into the textarea is their own text.
const untranslated = (el: Element) => {
  const modal = el.querySelector(".modal-overlay");
  if (!modal) throw new Error("no modal");
  const typed = (modal.querySelector<HTMLTextAreaElement>("#import-text")?.value ?? "").trim();
  return findUntranslatedText(modal, { allow: ALLOW }).filter((s) => s !== typed);
};

async function setText(el: Element | null, value: string) {
  if (!el) throw new Error("setText: no element");
  await act(async () => {
    const set = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!;
    set.call(el, value);
    el.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await settle();
}

async function openImport(dataLayer: LibraryDataLayer): Promise<HTMLElement> {
  const el = await render(<Library dataLayer={dataLayer} {...pseudoProps()} />);
  await click(el.querySelectorAll(".library-subtab")[2]); // MCP servers
  await click(el.querySelector(".console-btn:not(.console-primary)")); // Import…
  expect(el.querySelector(".library-modal")).not.toBeNull();
  return el;
}

const buttons = (el: Element) => [...el.querySelectorAll(".modal-buttons button")];

describe("pseudo-locale", () => {
  it("TestImport_EveryStepIsTranslated", async () => {
    const data: LibraryDataLayer = {
      ...stubDataLayer(),
      createDef: async () => ({}) as never,
      forkDef: () => Promise.reject(new Error("server-said-no")),
    };
    const el = await openImport(data);
    const seen = new Set<string>();
    const check = () => untranslated(el).forEach((s) => seen.add(s));

    // The source step, then text it cannot classify.
    check();
    await setText(el.querySelector("#import-text"), "hello there");
    await click(buttons(el)[1]);
    expect(el.querySelector(".modal-err")).not.toBeNull();
    check();

    // Bad JSON as an mcp config: the parser's own message is data.
    await click(el.querySelectorAll("input[name=import-kind]")[2]);
    await setText(el.querySelector("#import-text"), "{not-json");
    await click(buttons(el)[1]);
    expect(el.querySelector(".modal-err")).not.toBeNull();
    check();

    // The preview.
    await setText(el.querySelector("#import-text"), MCP_JSON);
    await click(buttons(el)[1]);
    expect(el.querySelectorAll(".import-row").length).toBe(3);
    expect(el.querySelector(".import-row-blocked")).not.toBeNull();
    check();

    // Commit: jobs is forked (and fails), the stdio row is skipped, web-search is created.
    await click(buttons(el)[1]);
    expect(el.querySelector(".import-result-ok")).not.toBeNull();
    expect(el.querySelector(".import-result-error")).not.toBeNull();
    expect(el.querySelector(".import-result-skipped")).not.toBeNull();
    check();

    expect([...seen]).toEqual([]);
  });

  it("TestImport_SkillSourceAndBackAreTranslated", async () => {
    const el = await openImport({ ...stubDataLayer(), forkDef: async () => ({}) as never });
    const seen = new Set<string>();
    const check = () => untranslated(el).forEach((s) => seen.add(s));
    await click(el.querySelectorAll("input[name=import-kind]")[1]);
    // An empty body is refused.
    await setText(el.querySelector("#import-text"), "---\nname: web search\n---\n");
    await click(buttons(el)[1]);
    expect(el.querySelector(".modal-err")).not.toBeNull();
    check();
    // A good one over a skill the runtime has (summarize): a fork, with its name sanitized.
    await setText(el.querySelector("#import-text"), "---\nname: summarize!\n---\nDo it.");
    await click(buttons(el)[1]);
    expect(el.querySelector(".import-action-fork")).not.toBeNull();
    expect(el.querySelector(".import-row-note")).not.toBeNull();
    check();
    await click(buttons(el)[0]); // ← Back
    check();
    await click(buttons(el)[1]);
    await click(buttons(el)[1]); // Import
    expect(el.querySelector(".import-result-ok")).not.toBeNull();
    check();
    expect([...seen]).toEqual([]);
  });
});

describe("english", () => {
  it("TestImport_ParserReportsUnchangedEnglish", () => {
    const r = parseMcpJson(MCP_JSON);
    expect(r.warnings.map((m) => importText(m))).toEqual([
      "`registries` block ignored — loomcycle has no remote-registry surface (airgapped-friendly).",
      'server "bad": skipped (not an object)',
    ]);
    expect(r.candidates.find((c) => c.name === "web-search")?.warnings.map((m) => importText(m))).toEqual([
      'name sanitized: "web search" → "web-search"',
    ]);
  });
});
