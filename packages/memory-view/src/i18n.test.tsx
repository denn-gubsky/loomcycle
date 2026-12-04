// @vitest-environment happy-dom
// The memory browser in the pseudo-locale: every tab (Entries, Facts, Search,
// Activity) with its panes, banners, menus and dialogs opened. Text left in
// plain English skipped the catalog. Plus the root's lang attribute, a uk smoke
// check, and the non-React helpers that take a translator.
import { act, createElement, type ReactElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { buildState, makeT, pseudoBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import MemoryView, { type MemoryViewProps } from "./MemoryView";
import type { MemoryDataLayer } from "./lib/dataLayer";
import type { ChangeFamily, ChangeFeedFrame, EmbedderHealth, MemoryChangeRow } from "./lib/changeFeed";
import { describeChange, embedderNotice } from "./lib/changeFeed";
import { countLabel } from "./lib/keyTree";
import { vouchNotice } from "./lib/factVerdict";
import type { FactRow, MemoryEntry } from "./types";
import { NAMESPACE, en } from "./i18n/en";
import uk from "./locales/uk";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let mounted: { root: Root; el: HTMLElement } | null = null;
afterEach(() => {
  if (mounted) {
    act(() => mounted!.root.unmount());
    mounted.el.remove();
    mounted = null;
  }
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  try {
    localStorage.clear();
  } catch {
    // no storage in this environment
  }
});

async function mount(element: ReactElement): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () => {
    root.render(element);
  });
  mounted = { root, el };
  await settle();
  return el;
}

async function settle() {
  for (let i = 0; i < 6; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  }
}

async function until(cond: () => boolean, what: string) {
  for (let i = 0; i < 100; i++) {
    if (cond()) return;
    await act(async () => {
      await new Promise((r) => setTimeout(r, 5));
    });
  }
  throw new Error(`timed out waiting for ${what}`);
}

async function click(n: Element | null | undefined) {
  if (!n) throw new Error("nothing to click");
  await act(async () => {
    n.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
  await settle();
}

async function typeInto(input: HTMLInputElement | null, v: string) {
  if (!input) throw new Error("no input");
  await act(async () => {
    const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    set.call(input, v);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await settle();
}

const rowNamed = (el: Element, name: string) =>
  Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"]')).find(
    (li) => li.querySelector(":scope > .etree-row > .etree-name")?.textContent === name,
  );

// ---- One data layer that answers for every tab.
const entry = (key: string, over: Partial<MemoryEntry> = {}): MemoryEntry => ({
  key,
  value: { note: key },
  created_at: "2026-11-01T10:00:00Z",
  updated_at: "2026-11-02T10:00:00Z",
  ...over,
});
const fact = (id: string, title: string, over: Partial<FactRow> = {}): FactRow => ({
  id,
  document_id: "doc1",
  position: 0,
  title,
  type: "person",
  revision: 1,
  entity: { retired: false },
  ...over,
});
const change = (seq: number, type: MemoryChangeRow["type"], over: Partial<MemoryChangeRow> = {}): MemoryChangeRow => ({
  seq,
  type,
  scope: "user",
  scope_id: "alice",
  at: `2026-12-02T10:0${seq}:00Z`,
  ...over,
});

function feed(enabled: boolean, embedder?: EmbedderHealth) {
  const rows: Record<ChangeFamily, MemoryChangeRow[]> = {
    memory: [change(1, "memory.set", { key: "memory/fact/a" }), change(2, "memory.scope_deleted")],
    documents: [change(3, "document.chunk.updated", { chunk_id: "c1234567890abcdef" })],
  };
  return vi.fn((family: ChangeFamily, opts?: { signal?: AbortSignal }) =>
    (async function* (): AsyncGenerator<ChangeFeedFrame> {
      yield { kind: "status", status: { enabled, since: 0, embedder } };
      if (!enabled) return;
      for (const c of rows[family]) yield { kind: "change", change: c };
      await new Promise<void>((resolve) => opts?.signal?.addEventListener("abort", () => resolve()));
    })(),
  );
}

function layer(over: Partial<Record<keyof MemoryDataLayer, unknown>> = {}): MemoryDataLayer {
  const entries = [
    entry("memory/fact/x"),
    entry("memory/fact/y", { expires_at: "2027-01-01T00:00:00Z" }),
    entry("doc.chunk:c1"),
    entry("plain"),
  ];
  const known: Record<string, unknown> = {
    listScopes: vi.fn(async () => ({ scopes: [{ name: "user", description: "" }, { name: "tenant", description: "" }] })),
    listScopeIDs: vi.fn(async () => ({
      scope: "user",
      scope_ids: [{ scope_id: "alice", key_count: 4, bytes: 2048, updated_at: "2026-11-02T10:00:00Z" }],
    })),
    listEntries: vi.fn(async () => ({
      scope: "user",
      scope_id: "alice",
      entries,
      truncated: false,
      embedding_metadata: { "memory/fact/x": { provider: "openai", model: "small", dimension: 1536 } },
    })),
    getEntry: vi.fn(async (_s: string, sid: string, key: string) => ({ scope: "user", scope_id: sid, entry: entry(key) })),
    embedStats: vi.fn(async () => ({
      scope: "user",
      models: [{ provider: "openai", model: "small", dimension: 1536, row_count: 3 }],
      total_embedding_bytes: 10,
    })),
    reembed: vi.fn(async (_s: string, _sid: string, opts: { dryRun?: boolean }) =>
      opts.dryRun
        ? {
            scope: "user",
            scope_id: "alice",
            dry_run: true,
            rows_to_reembed: 2,
            sample_keys: ["k1", "k2"],
            sample_keys_capped: true,
            current_embedder: { provider: "openai", model: "small", dimension: 1536 },
          }
        : {
            scope: "user",
            scope_id: "alice",
            dry_run: false,
            rows_reembedded: 1,
            rows_failed: 1,
            failed_keys: ["k2"],
            current_embedder: { provider: "openai", model: "small", dimension: 1536 },
          },
    ),
    backfillEmbeddings: vi.fn(async (_s: string, _sid: string, opts: { dryRun?: boolean }) => ({
      scope: "user",
      scope_id: "alice",
      dry_run: !!opts.dryRun,
      candidates: 3,
      embedded: 1,
      failed: 1,
      skipped_empty: 1,
      more: true,
      sample_keys: ["k1"],
    })),
    purgeStaleEmbeddings: vi.fn(async (_s: string, _sid: string, opts: { dryRun?: boolean }) => ({
      scope: "user",
      scope_id: "alice",
      dry_run: !!opts.dryRun,
      scanned: 5,
      stale: 2,
      purged: 0,
      failed: 1,
      truncated: true,
    })),
    listFacts: vi.fn(async () => ({
      facts: [
        fact("f1", "Ada runs the platform team", { entity: { retired: false, class: "evidential" } }),
        fact("f2", "Bob likes tea", { entity: { retired: true, judged_at: 1, withheld: true } }),
      ],
      count: 2,
      truncated: true,
    })),
    getChunk: vi.fn(async (_scope: string, id: string) => ({
      id,
      document_id: "doc1",
      title: id === "f1" ? "Ada runs the platform team" : "",
      type: "person",
      status: "draft",
      body: "body of " + id,
      entity: {
        retired: true,
        class: "derived",
        origin: "operator",
        natural_key: "nk",
        run_id: "r1",
        session_id: "s1",
        confidence: 0.9,
        valid_at: 1_700_000_000_000_000_000,
        created_at: 1_700_000_000_000_000_000,
        judged_at: 1,
        judged_by: "judge-agent",
        judge_reason: "the quote says so",
      },
    })),
    getEdges: vi.fn(async () => ({
      edges: [
        { from_id: "f1", to_id: "f0", kind: "supersedes", auto: false, to_title: "Older" },
        { from_id: "f9", to_id: "f1", kind: "supersedes", auto: false, from_title: "Newer" },
        { from_id: "f1", to_id: "f5", kind: "cites", auto: false, to_title: "Other" },
      ],
      truncated: false,
    })),
    verificationStats: vi.fn(async () => ({
      facts: 10,
      judged: 0,
      supported: 4,
      withheld: 1,
      awaiting_judge: 2,
      unverifiable_no_span: 3,
      verified_share: 0.4,
    })),
    remember: vi.fn(async () => ({})),
    judgeFact: vi.fn(async () => ({})),
    whoami: vi.fn(async () => ({ subject: "alice", tenant: "t" })),
    listUserIds: vi.fn(async () => ["alice", "bob"]),
    listAgentNames: vi.fn(async () => ["planner"]),
    search: vi.fn(async () => ({
      scope: "user",
      scope_id: "alice",
      entries: [
        {
          key: "doc.chunk:c1",
          value: "prose",
          score: 0.81,
          rank_score: 0.7,
          embedded_with: { provider: "openai", model: "small" },
          kind: "document",
          chunk_id: "f1",
          document: "Handbook",
          title: "Onboarding",
        },
        {
          key: "memory/fact/x",
          value: { note: "x" },
          score: 0.5,
          rank_score: 0.4,
          embedded_with: { provider: "openai", model: "small" },
          kind: "fact",
        },
      ],
    })),
    streamChanges: feed(true, { state: "failing", provider: "openai", model: "small", calls: 9, failures: 2, last_failure_kind: "timeout" }),
    ...over,
  };
  return new Proxy(known, {
    get: (t, k) => (typeof k === "string" && k in t ? t[k] : undefined),
  }) as unknown as MemoryDataLayer;
}

// Text the fixtures supply, and identifiers no catalog translates: subjects,
// keys, scope names (wire values), model names, the modal's example ids, and
// what the pseudo-locale's dates and sizes print.
// Longest first: an entry is cut out of the text, so "agent" must not split
// "judge-agent" before it is matched whole.
const ALLOW: ReadonlyArray<string | RegExp> = [
  "Ada runs the platform team",
  "Bob likes tea",
  "the quote says so",
  "judge-agent",
  "company-policy",
  "researcher-agent",
  /\b(memory|document)\.[a-z_.]+/,
  "alice",
  "bob",
  "planner",
  "user",
  "tenant",
  "agent",
  "memory",
  "fact",
  "doc.chunk",
  "plain",
  "openai/small",
  "openai",
  "small",
  "person",
  "draft",
  "body of f1",
  "note",
  "Older",
  "Newer",
  "Other",
  "cites",
  "Handbook",
  "Onboarding",
  "timeout",
  "connection",
  "dataLayer",
  "client",
  /\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\b/,
  /\b[AP]M\b/,
  /\bkB\b/,
];

function untranslated(root: Element = document.body): string[] {
  return findUntranslatedText(root, { allow: ALLOW });
}

const pseudo: Pick<MemoryViewProps, "locale" | "catalogs"> = {
  locale: "en-XA",
  catalogs: [pseudoBundle(NAMESPACE, en)],
};

describe("the memory browser's root", () => {
  it("TestRootI18n_CarriesLangOnlyWhenGivenALocale", async () => {
    let el = await mount(createElement(MemoryView, { dataLayer: layer(), locale: "uk", catalogs: [uk] }));
    expect(el.querySelector(".loomcycle-memory-view")?.getAttribute("lang")).toBe("uk");
    act(() => mounted!.root.unmount());
    mounted!.el.remove();
    mounted = null;
    el = await mount(createElement(MemoryView, { dataLayer: layer() }));
    expect(el.querySelector(".loomcycle-memory-view")?.hasAttribute("lang")).toBe(false);
  });

  it("TestRootI18n_NoSourceBannerIsTranslated", async () => {
    const el = await mount(createElement(MemoryView, { ...pseudo }));
    expect(el.querySelector(".error-banner")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestRootI18n_UkrainianTabsAndEntries", async () => {
    const el = await mount(createElement(MemoryView, { dataLayer: layer(), locale: "uk", catalogs: [uk] }));
    expect(Array.from(el.querySelectorAll('[role="tab"]')).map((n) => n.textContent)).toEqual([
      "Записи",
      "Факти",
      "Пошук",
      "Активність",
    ]);
    await until(() => !!rowNamed(el, "alice"), "the subject");
    expect(rowNamed(el, "alice")?.querySelector(".etree-count")?.getAttribute("aria-label")).toBe("4 ключі");
  });
});

describe("the memory browser in the pseudo-locale", () => {
  it("TestEntriesI18n_TreeDetailsBannersAndDialogAreTranslated", async () => {
    vi.stubGlobal("confirm", () => true);
    const el = await mount(createElement(MemoryView, { dataLayer: layer(), ...pseudo }));
    await until(() => !!rowNamed(el, "alice"), "the subject");
    expect(untranslated(el)).toEqual([]);

    // The subject: its size, embeddings and maintenance, and each banner.
    await click(rowNamed(el, "alice")?.querySelector(".etree-row"));
    await until(() => !!el.querySelector(".embed-badge"), "the embed badge");
    expect(untranslated(el)).toEqual([]);
    const actions = () => Array.from(el.querySelectorAll<HTMLElement>(".mv-actions-row .mv-btn"));
    await click(actions()[0]);
    await until(() => !!el.querySelector(".reembed-banner"), "the reembed plan");
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".reembed-commit-btn"));
    await until(() => !!el.querySelector(".reembed-realrun"), "the reembed outcome");
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".reembed-dismiss-btn"));
    for (const i of [1, 2]) {
      await click(actions()[i]);
      await until(() => !!el.querySelector(".reembed-banner"), "a maintenance plan");
      expect(untranslated(el)).toEqual([]);
      await click(el.querySelector(".reembed-commit-btn"));
      await settle();
      expect(untranslated(el)).toEqual([]);
      await click(el.querySelector(".reembed-dismiss-btn"));
    }

    // Folders, keys with their marks, a folder and a key in the detail pane.
    await until(() => !!rowNamed(el, "memory"), "the folders");
    await click(rowNamed(el, "memory")?.querySelector(".etree-row"));
    await until(() => !!rowNamed(el, "fact"), "the sub-folder");
    expect(untranslated(el)).toEqual([]);
    await click(rowNamed(el, "fact")?.querySelector(".etree-row"));
    await until(() => !!rowNamed(el, "y"), "the keys");
    expect(el.querySelector(".mv-mark-ttl")).not.toBeNull();
    expect(el.querySelector(".mv-mark-embed")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(rowNamed(el, "y")?.querySelector(".etree-row"));
    expect(el.querySelector(".mv-json")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);

    // The edit dialog, then a new entry.
    await click(el.querySelector(".mv-btn-primary"));
    expect(el.querySelector(".modal")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(Array.from(el.querySelectorAll(".modal-buttons button"))[0]);
    await click(el.querySelector('.mv-toolbar-actions .mv-icon-btn[aria-label]'));
    expect(el.querySelector(".modal")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(Array.from(el.querySelectorAll(".modal-buttons button"))[0]);

    // Collapsed: the rail.
    await click(el.querySelector(".mv-collapse"));
    expect(el.querySelector(".mv-rail-button")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestFactsI18n_ListCoverageMenuAndInspectorAreTranslated", async () => {
    const el = await mount(
      createElement(MemoryView, { dataLayer: layer(), defaultTab: "facts", onRunConsolidation: () => {}, ...pseudo }),
    );
    await until(() => !!el.querySelector('[role="treeitem"]'), "the facts");
    await until(() => !!el.querySelector(".fact-coverage"), "the coverage strip");
    expect(el.querySelector(".mv-tree-note")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);

    // The add menu, then the remember box.
    await click(el.querySelector('[aria-haspopup="menu"]'));
    expect(el.querySelectorAll('[role="menuitem"]').length).toBe(2);
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector('[role="menuitem"]'));
    expect(el.querySelector(".fact-remember input")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);

    // The inspector: axes, provenance, chain, related, verdict; then arm a verdict.
    await click(el.querySelector('[role="treeitem"] .etree-row'));
    await until(() => (el.textContent ?? "").includes("body of f1"), "the body");
    expect(el.querySelector(".fact-chain")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".fact-verdict-actions button"));
    expect(el.querySelector(".fact-verdict-form")).not.toBeNull();
    expect(el.querySelector(".fact-verdict-vouch")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);

    await click(el.querySelector(".mv-collapse"));
    expect(untranslated(el)).toEqual([]);
  });

  it("TestSearchI18n_IntroResultsAndBothDetailsAreTranslated", async () => {
    const el = await mount(
      createElement(MemoryView, { dataLayer: layer(), defaultTab: "search", onOpenDocument: () => {}, ...pseudo }),
    );
    await until(() => !!el.querySelector(".mv-tree-empty"), "the intro");
    expect(untranslated(el)).toEqual([]);
    // The suggestions list.
    await click(el.querySelector(".mv-combobox-toggle"));
    expect(el.querySelector(".mv-combobox-menu")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);

    await typeInto(el.querySelector<HTMLInputElement>('input[type="search"]'), "tea");
    await act(async () => {
      el.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    });
    await until(() => el.querySelectorAll('[role="treeitem"]').length === 2, "the results");
    expect(untranslated(el)).toEqual([]);
    const items = el.querySelectorAll('[role="treeitem"] .etree-row');
    await click(items[0]);
    await until(() => (el.textContent ?? "").includes("body of f1"), "the document hit");
    expect(untranslated(el)).toEqual([]);
    await click(items[1]);
    expect(el.querySelector(".mv-json")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestSearchI18n_NoEmbedderStateIsTranslated", async () => {
    const data = layer({
      embedStats: vi.fn(async () => {
        throw new Error("503");
      }),
    });
    const el = await mount(createElement(MemoryView, { dataLayer: data, defaultTab: "search", ...pseudo }));
    await until(() => !!el.querySelector('input[type="search"]:disabled'), "the no-embedder state");
    expect(untranslated(el)).toEqual([]);
  });

  it("TestActivityI18n_LiveFeedDetailAndEmbedderNoteAreTranslated", async () => {
    const el = await mount(createElement(MemoryView, { dataLayer: layer(), defaultTab: "activity", ...pseudo }));
    await until(() => el.querySelectorAll('[role="option"]').length === 3, "the changes");
    expect(el.querySelector(".mv-list-warn")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    for (const opt of Array.from(el.querySelectorAll('[role="option"]'))) {
      await click(opt);
      expect(el.querySelector(".mv-meta-grid")).not.toBeNull();
      expect(untranslated(el)).toEqual([]);
    }
    // Paused, filtered to nothing, collapsed.
    await click(el.querySelector('.mv-toolbar-actions .mv-icon-btn'));
    await typeInto(el.querySelector<HTMLInputElement>('input[type="search"]'), "nobody");
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".mv-collapse"));
    expect(untranslated(el)).toEqual([]);
  });

  it("TestActivityI18n_OffAndUnsupportedStatesAreTranslated", async () => {
    let el = await mount(
      createElement(MemoryView, {
        dataLayer: layer({ streamChanges: feed(false, { state: "absent", calls: 0, failures: 0 }) }),
        defaultTab: "activity",
        ...pseudo,
      }),
    );
    await until(() => !!el.querySelector(".mv-badge-disabled"), "the off state");
    expect(untranslated(el)).toEqual([]);
    act(() => mounted!.root.unmount());
    mounted!.el.remove();
    mounted = null;
    el = await mount(
      createElement(MemoryView, { dataLayer: layer({ streamChanges: undefined }), defaultTab: "activity", ...pseudo }),
    );
    expect(el.querySelector(".mv-badge-unsupported")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });
});

describe("the helpers that take a translator", () => {
  const ukT = makeT(buildState({ locale: "uk", catalogs: [uk] }), NAMESPACE, en);

  it("TestHelpersI18n_DefaultToEnglishAndTranslateWhenGivenT", () => {
    expect(countLabel(3, true)).toBe("3 keys");
    expect(countLabel(3, true, "keys", ukT)).toBe("3 ключі");
    expect(countLabel(5, false, "subjects", ukT)).toBe("5+ суб’єктів");
    const row: MemoryChangeRow = { seq: 1, type: "memory.scope_deleted", scope: "user", scope_id: "a", at: "" };
    expect(describeChange(row)).toBe("(whole scope)");
    expect(describeChange(row, ukT)).toBe("(уся область)");
    expect(embedderNotice({ state: "absent", calls: 0, failures: 0 }, ukT)).toContain("Ембедер не налаштовано");
    expect(vouchNotice(undefined, ukT)).toContain("САМЕ ВИ");
  });
});
