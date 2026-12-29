// @vitest-environment happy-dom
// The browser in the pseudo-locale: the tabs, the name tree, the lineage panel
// and the definition views. Text left in plain English skipped the catalog.
import { act } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import Library from "./Library";
import uk from "./locales/uk";
import { browse as ukBrowse } from "./i18n/uk/browse";
import { FIXTURE_TEXT, byText, click, pseudoProps, render, settle, stubDataLayer } from "./i18n/testkit";
import type { LibraryDataLayer } from "./lib/dataLayer";
import type { DefRow, LibraryEntry } from "./types";

// ---- A richer runtime than the testkit's: every chip, mark and definition view.
const at = "2026-11-30T10:00:00Z";
const agentRows: Record<string, DefRow[]> = (() => {
  const a1: DefRow = {
    def_id: "def-a1", name: "chat/high", version: 1, created_at: at, retired: true,
    definition: {
      description: "Talks", system_prompt: "Be brief.", tools: ["WebFetch"], skills: ["summarize"],
      memory_scopes: ["user"], tool_modes: { Document: "read" }, internal: true, allow_overrides: false,
      retention: "none", tier: "middle", max_iterations: 8,
    },
  };
  const a2: DefRow = { ...a1, def_id: "def-a2", version: 2, parent_def_id: "def-a1", retired: false, content_sha256: "abcdef0123456789abcdef" };
  const b1: DefRow = {
    def_id: "def-b1", name: "legacy", version: 1, created_at: at, bootstrapped_from_static: true,
    definition: { description: "Old one", system_prompt: "Old." },
  };
  const g1: DefRow = { def_id: "def-g1", name: "gone", version: 1, created_at: at, retired: true, definition: {} };
  const s1: DefRow = { def_id: "def-s1", name: "stale", version: 1, created_at: at, retired: true, definition: {} };
  return { "chat/high": [a1, a2], legacy: [b1], gone: [g1], stale: [s1] };
})();
const agentEntries: LibraryEntry[] = [
  { name: "chat/high", source: "dynamic-only", in_static: false, in_substrate: true, version_count: 2, live_version_count: 1,
    active_def_id: "def-a2", latest_version: 2, context_window: 200000 },
  { name: "legacy", source: "both", in_static: true, in_substrate: true, version_count: 1, live_version_count: 1,
    static_definition: { description: "Old one", system_prompt: "Old." } },
  { name: "gone", source: "dynamic-only", in_static: false, in_substrate: true, version_count: 1, live_version_count: 0 },
  { name: "stale", source: "dynamic-only", in_static: false, in_substrate: true, version_count: 1, live_version_count: 0,
    active_def_id: "def-s1", active_retired: true },
];
const skillEntries: LibraryEntry[] = [
  { name: "summarize", source: "static-only", in_static: true, in_substrate: false, version_count: 0,
    static_definition: { description: "Summarizes text", body: "Summarize.", tools: ["WebFetch"] } },
];
const mcpRows: Record<string, DefRow[]> = {
  jobs: [{ def_id: "def-m1", name: "jobs", version: 1, created_at: at, definition: {
    transport: "http", url: "https://example.test/mcp", headers: { Authorization: "Bearer abcdefghijklmnop" },
    discovered_tools: [{ name: "search", description: "Searches jobs", input_schema: { type: "object" } }, { name: "" }],
  } }],
  quiet: [{ def_id: "def-m2", name: "quiet", version: 1, created_at: at, definition: { transport: "http", url: "https://example.test/mcp" } }],
};
const mcpEntries: LibraryEntry[] = ["jobs", "quiet"].map((name) => ({
  name, source: "dynamic-only", in_static: false, in_substrate: true, version_count: 1, live_version_count: 1,
  active_def_id: mcpRows[name]![0]!.def_id, latest_version: 1,
}));
const hookRows: DefRow[] = [{ def_id: "def-h1", name: "gate", version: 1, created_at: at, definition: {
  description: "Checks calls", event: "pre", match: { tools: ["WebFetch"] }, fail_mode: "closed", timeout_ms: 5000,
  root_metadata_keys: ["project"],
  body: { kind: "http", url: "https://example.test/hook", headers: { "X-Key": "$cred:hookkey" } },
} }];
const hookEntries: LibraryEntry[] = [{ name: "gate", source: "dynamic-only", in_static: false, in_substrate: true,
  version_count: 1, live_version_count: 1, active_def_id: "def-h1", latest_version: 1 }];

function richDataLayer(over: Partial<LibraryDataLayer> = {}): LibraryDataLayer {
  const rows: Record<string, DefRow[]> = { ...agentRows, ...mcpRows, gate: hookRows };
  return {
    ...stubDataLayer(),
    listAgents: async () => ({ entries: agentEntries }),
    listSkills: async () => ({ entries: skillEntries }),
    listMcpServers: async () => ({ entries: mcpEntries }),
    listHooks: async () => ({ entries: hookEntries }),
    listDefVersionsByName: async (_kind, name) => ({ name, versions: rows[name] ?? [] }),
    ...over,
  };
}

function emptyDataLayer(): LibraryDataLayer {
  return richDataLayer({
    listAgents: async () => ({ entries: [] }),
    listSkills: async () => ({ entries: [] }),
    listMcpServers: async () => ({ entries: [] }),
    listHooks: async () => ({ entries: [] }),
  });
}

// Text this file's fixture supplies, and identifiers the definition views show as
// written: the field keys (labels), wire values, the admin route, and a date the
// formatter writes (the pseudo-locale formats dates as English).
const exact = (...s: string[]) => s.map((x) => new RegExp(`^${x.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}$`));
// Longer texts first: an entry strips its text wherever it occurs.
const ALLOW: ReadonlyArray<string | RegExp> = [
  /^static:[a-z]+$/,
  "chat/high", "chat", "high", "legacy", "gone", "stale", "quiet", "gate", "Talks", "Old one", "Searches jobs", "Checks calls",
  "https://example.test/hook", "boom-error", "closed", "project",
  ...exact(
    "description", "system_prompt", "tools", "skills", "memory_scopes", "tool_modes", "def_id", "body", "transport",
    "url", "headers", "discovered_tools", "event",
    "user", "Document: read", "internal", "allow_overrides: false", "retention: none", "tier", "middle", "max_iterations",
    "search", "pre",
  ),
  ...FIXTURE_TEXT,
  /POST \/v1\/_[a-z]+/,
  /^[A-Z][a-z]{2} \d{1,2}, \d{4}, \d{1,2}:\d{2}[\s ][AP]M$/,
];

const untranslated = (el: Element) => findUntranslatedText(el, { allow: ALLOW });

// The surfaces the walk must reach, so a fixture change cannot quietly skip one.
const SURFACES = [
  ".def-chip-active", ".def-chip-effective", ".def-chip-retired", ".def-chip-bootstrap", ".console-mark-warn",
  ".def-tool-detail", ".def-tool-empty", ".console-meta-grid", ".def-body",
];

/** Each visible version of the selected entry, one after the other. */
async function eachVersion(el: Element, seen: Set<string>, reached: Set<string>) {
  const n = el.querySelectorAll(".lib-version").length;
  for (let i = 0; i < n; i++) {
    await click(el.querySelectorAll(".lib-version")[i]);
    for (const pill of el.querySelectorAll(".def-tool-pill")) await click(pill);
    untranslated(el).forEach((s) => seen.add(s));
    for (const sel of SURFACES) if (el.querySelector(sel)) reached.add(sel);
  }
}

async function typeInto(input: Element | null, value: string) {
  if (!input) throw new Error("typeInto: no element");
  await act(async () => {
    const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    set.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await settle();
}

afterEach(() => {
  delete (window as { confirm?: unknown }).confirm;
});

describe("pseudo-locale", () => {
  it("TestLibrary_BrowserHasNoHardCodedEnglish", async () => {
    const el = await render(<Library dataLayer={stubDataLayer()} {...pseudoProps()} />);
    await click(byText(el, "*", "researcher"));
    expect(untranslated(el)).toEqual([]);
  });

  it("TestLibrary_EveryTabEntryAndVersionIsTranslated", async () => {
    const el = await render(<Library dataLayer={richDataLayer()} {...pseudoProps()} />);
    const seen = new Set<string>();
    const reached = new Set<string>();
    const tabs = el.querySelectorAll(".library-subtab");
    expect(tabs.length).toBe(4);
    for (let i = 0; i < tabs.length; i++) {
      await click(el.querySelectorAll(".library-subtab")[i]);
      // Show the retired / inactive entries too, then visit every name.
      const hide = el.querySelector<HTMLInputElement>(".lib-check input");
      if (hide?.checked) await click(hide);
      const names = [...el.querySelectorAll(".etree-row")];
      for (const row of names) {
        await click(row);
        untranslated(el).forEach((s) => seen.add(s));
        await eachVersion(el, seen, reached);
      }
    }
    expect([...seen]).toEqual([]);
    expect([...reached].sort()).toEqual([...SURFACES].sort());
  });

  it("TestLibrary_FiltersAndTheirEmptyResultAreTranslated", async () => {
    const el = await render(<Library dataLayer={richDataLayer()} {...pseudoProps()} />);
    const seen = new Set<string>();
    for (const b of el.querySelectorAll(".console-segmented button")) {
      await click(b);
      untranslated(el).forEach((s) => seen.add(s));
    }
    await click(el.querySelector(".lib-check input"));
    await typeInto(el.querySelector(".console-find input"), "zzz");
    expect(el.querySelector(".console-tree-note")).not.toBeNull();
    untranslated(el).forEach((s) => seen.add(s));
    expect([...seen]).toEqual([]);
  });

  it("TestLibrary_EmptyTabsAreTranslated", async () => {
    const el = await render(<Library dataLayer={emptyDataLayer()} {...pseudoProps()} />);
    const seen = new Set<string>();
    for (let i = 0; i < 4; i++) {
      await click(el.querySelectorAll(".library-subtab")[i]);
      expect(el.querySelector(".console-tree-note")).not.toBeNull();
      untranslated(el).forEach((s) => seen.add(s));
    }
    expect([...seen]).toEqual([]);
  });

  it("TestLibrary_ConfirmationsAndFailuresAreTranslated", async () => {
    const asked: string[] = [];
    // happy-dom has no window.confirm: the test supplies one.
    (window as { confirm?: (m?: string) => boolean }).confirm = vi.fn((m?: string) => {
      asked.push(String(m));
      return true;
    });
    const boom = () => Promise.reject(new Error("boom-error"));
    const el = await render(
      <Library dataLayer={richDataLayer({ promoteDef: boom, retireDef: boom, rediscoverMcpServerDef: boom })} {...pseudoProps()} />,
    );
    const seen = new Set<string>();
    // legacy's v1 is neither active nor retired: it can be promoted and retired.
    await click(byText(el, ".etree-name", "legacy"));
    await click([...el.querySelectorAll(".lib-version")].find((b) => b.getAttribute("title") === "def-b1"));
    const actions = () => [...el.querySelectorAll(".console-detail-actions button")];
    // Promote, then Retire: the last two buttons.
    await click(actions().at(-2));
    expect(el.querySelector(".error-banner")?.textContent).toContain("boom-error");
    untranslated(el).forEach((s) => seen.add(s));
    await click(actions().at(-1));
    untranslated(el).forEach((s) => seen.add(s));
    // Rediscover on the MCP tab: the first action.
    await click(el.querySelectorAll(".library-subtab")[2]);
    await click(actions()[0]);
    untranslated(el).forEach((s) => seen.add(s));
    expect(asked.length).toBe(2);
    for (const m of asked) {
      const div = document.createElement("div");
      div.textContent = m;
      untranslated(div).forEach((s) => seen.add(`confirm: ${s}`));
    }
    expect([...seen]).toEqual([]);
  });

  it("TestLibrary_LoadFailureBannerIsTranslated", async () => {
    const el = await render(
      <Library dataLayer={richDataLayer({ listAgents: () => Promise.reject(new Error("boom-error")) })} {...pseudoProps()} />,
    );
    expect(el.querySelector(".error-banner")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });
});

describe("rendering", () => {
  it("TestLibrary_EnglishUnchangedWithoutProvider", async () => {
    const el = await render(<Library dataLayer={richDataLayer()} />);
    const tabs = [...el.querySelectorAll(".library-subtab")].map((b) => b.textContent);
    expect(tabs).toEqual(["Agents 4", "Skills 1", "MCP Servers 2", "Hooks 1"]);
    expect(el.querySelector(".console-primary")?.textContent).toBe("+ New");
    expect(el.querySelector(".console-primary")?.getAttribute("title")).toBe("New Agent");
    expect(el.querySelector(".lib-check")?.textContent).toBe(" hide retired");
    expect(el.querySelector(".console-find input")?.getAttribute("placeholder")).toBe("filter (doc/ = doc/*)…");
    expect(el.textContent).toContain("2 versions · 1 live");
    expect(el.textContent).toContain("context window 200k");
    expect(el.textContent).toContain("versions 2 — select one to show it");
    await click(el.querySelectorAll(".library-subtab")[3]);
    expect(el.textContent).toContain("fail closed · timeout 5000 ms");
    expect(el.textContent).toContain("top run metadata keysproject");
  });

  it("TestLibrary_TabLabelInUkrainian", async () => {
    const el = await render(<Library dataLayer={richDataLayer()} locale="uk" catalogs={[uk]} />);
    expect(el.querySelector(".library-subtab")?.textContent).toBe(`${ukBrowse["tabs.agents"]} 4`);
    expect(el.textContent).not.toContain("Agents");
  });
});
