// Helpers for the i18n tests (src/i18n*.test.tsx): render with a stub data
// layer, wait for it, click, and the pseudo-locale props. Not part of the
// published build (tsconfig.lib.json excludes it). A test file that uses it
// starts with `// @vitest-environment happy-dom`.
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach } from "vitest";
import { pseudoBundle } from "@loomcycle/i18n";
import type { LibraryProps } from "../Library";
import { NAMESPACE, en } from "./en";
import type { LibraryDataLayer } from "../lib/dataLayer";
import type { DefRow, LibraryEntry } from "../types";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
});

/** Renders `node` and lets the data layer's promises settle. */
export async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => {
    root!.render(node);
  });
  await settle();
  return host;
}

/** Lets pending promises (the data layer's) and the renders they cause finish. */
export async function settle(): Promise<void> {
  for (let i = 0; i < 5; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  }
}

export async function click(el: Element | null | undefined): Promise<void> {
  if (!el) throw new Error("click: no element");
  await act(async () => {
    (el as HTMLElement).click();
  });
  await settle();
}

/** The first element of `selector` whose text is `text`. */
export function byText(root: Element, selector: string, text: string): Element | undefined {
  return [...root.querySelectorAll(selector)].find((e) => e.textContent?.trim() === text);
}

// ---- A fixed runtime: one agent with two versions, one skill, one MCP server.
const created = "2026-11-30T10:00:00Z";
const agentV1: DefRow = {
  def_id: "def-a1", name: "researcher", version: 1, created_at: created,
  description: "Finds sources", definition: { description: "Finds sources", system_prompt: "You research.", tools: ["WebFetch"] },
};
const agentV2: DefRow = { ...agentV1, def_id: "def-a2", version: 2, parent_def_id: "def-a1" };
const skillV1: DefRow = {
  def_id: "def-s1", name: "summarize", version: 1, created_at: created,
  description: "Summarizes text", definition: { description: "Summarizes text", body: "Summarize." },
};
const mcpV1: DefRow = {
  def_id: "def-m1", name: "jobs", version: 1, created_at: created,
  definition: { transport: "http", url: "https://example.test/mcp" },
};
const entry = (row: DefRow, count: number): LibraryEntry => ({
  name: row.name, source: "dynamic-only", in_static: false, in_substrate: true,
  version_count: count, live_version_count: count, active_def_id: row.def_id,
  latest_version: count, last_updated: created,
});

export function stubDataLayer(): LibraryDataLayer {
  const versions: Record<string, DefRow[]> = {
    researcher: [agentV1, agentV2],
    summarize: [skillV1],
    jobs: [mcpV1],
  };
  const fail = () => Promise.reject(new Error("not in this test"));
  return {
    listAgents: async () => ({ entries: [entry(agentV2, 2)] }),
    listSkills: async () => ({ entries: [entry(skillV1, 1)] }),
    listMcpServers: async () => ({ entries: [entry(mcpV1, 1)] }),
    listDefVersionsByName: async (_kind, name) => ({ name, versions: versions[name] ?? [] }),
    createDef: fail,
    forkDef: fail,
    promoteDef: fail,
    retireDef: fail,
    rediscoverMcpServerDef: fail,
  } as LibraryDataLayer;
}

/** Text the fixture itself supplies, which no catalog translates. */
export const FIXTURE_TEXT: ReadonlyArray<string | RegExp> = [
  "researcher", "summarize", "jobs", "Finds sources", "Summarizes text", "You research.", "Summarize.",
  "WebFetch", "https://example.test/mcp", "http", /^def-[a-z0-9]+$/, /^v\d+$/,
];

/** The Library in the pseudo-locale: every string it shows from its catalog is
 *  accented, so plain English left in the DOM is text that skipped the catalog. */
export function pseudoProps(): Partial<LibraryProps> {
  return { locale: "en-XA", catalogs: [pseudoBundle(NAMESPACE, en)] };
}

