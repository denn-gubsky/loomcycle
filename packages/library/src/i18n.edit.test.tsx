// @vitest-environment happy-dom
// The create / fork / clone modals and the hook definition modal in the
// pseudo-locale: text left in plain English skipped the catalog. The definition
// fields inside them are @loomcycle/def-fields' own (its root carries the
// `loomcycle-def-fields` class) and are translated by def-fields' catalog, so
// the check runs on a copy of the modal with those subtrees taken out.
import { act, type ReactNode } from "react";
import { describe, expect, it } from "vitest";
import { LoomcycleI18nProvider, type CatalogBundle } from "@loomcycle/i18n";
import { checkCatalog, findUntranslatedText } from "@loomcycle/i18n/testing";
import LibraryEditModal, { type LibraryEditModalProps } from "./components/LibraryEditModal";
import HookDefEditModal from "./components/HookDefEditModal";
import { LibraryDataProvider, type LibraryDataLayer } from "./lib/dataLayer";
import { en } from "./i18n/en";
import { messages as ukMessages } from "./i18n/uk";
import { messages as ruMessages } from "./i18n/ru";
import uk from "./locales/uk";
import { click, pseudoProps, render, settle } from "./i18n/testkit";
import type { DefRow, LibraryEntry } from "./types";

// ---- Fixtures for these modals only.
const created = "2026-11-30T10:00:00Z";
// A yaml-static agent whose models map carries a tier the form does not render:
// its fork shows the "forks from yaml" note and the custom-tier warning.
const staticAgent: DefRow = {
  def_id: "static:researcher", name: "researcher", version: 1, created_at: created,
  definition: { system_prompt: "You research.", models: { custom1: [], low: [] } },
};
const skillRow: DefRow = {
  def_id: "def-s1", name: "summarize", version: 1, created_at: created, definition: { body: "Summarize." },
};
const mcpRow: DefRow = {
  def_id: "def-m1", name: "jobs", version: 1, created_at: created,
  definition: { transport: "http", url: "https://example.test/mcp" },
};
const hookRow: DefRow = { def_id: "def-h1", name: "gate", version: 1, created_at: created, definition: { event: "pre" } };
const takenEntry: LibraryEntry = {
  name: "researcher", source: "static-only", in_static: true, in_substrate: false, version_count: 1,
};

function layer(refusal = "not in this test"): LibraryDataLayer {
  const fail = () => Promise.reject(new Error(refusal));
  return {
    listAgents: async () => ({ entries: [] }),
    listSkills: async () => ({ entries: [] }),
    listMcpServers: async () => ({ entries: [] }),
    listDefVersionsByName: async (_kind, name) => ({ name, versions: [] }),
    createDef: fail,
    forkDef: fail,
    promoteDef: fail,
    retireDef: fail,
    rediscoverMcpServerDef: fail,
    listHooks: async () => ({ entries: [{ name: "gate", source: "dynamic-only", in_static: false, in_substrate: true, version_count: 1 }] }),
  } as LibraryDataLayer;
}

const noop = () => {};

function inLocale(node: ReactNode, opts: { locale?: string; catalogs?: readonly CatalogBundle[]; refusal?: string } = {}) {
  const tree = <LibraryDataProvider value={layer(opts.refusal)}>{node}</LibraryDataProvider>;
  return render(opts.locale ? <LoomcycleI18nProvider locale={opts.locale} catalogs={opts.catalogs}>{tree}</LoomcycleI18nProvider> : tree);
}

const pseudo = { locale: pseudoProps().locale!, catalogs: pseudoProps().catalogs! };

function modal(p: Partial<LibraryEditModalProps>): ReactNode {
  return <LibraryEditModal kind="agent" mode="create" onClose={noop} onSaved={noop} {...p} />;
}

async function type(el: Element | null | undefined, value: string): Promise<void> {
  if (!el) throw new Error("type: no element");
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  await act(async () => {
    Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(el, value);
    el.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await settle();
}

const submit = (el: Element) => click(el.querySelector(".modal-buttons button.primary"));

// What the modals show that no catalog translates: field keys, wire values,
// placeholders that are pure data, identifiers passed into messages, and the
// fixtures' own text. Single words are anchored to the whole text, so they
// cannot hide an untranslated sentence that happens to contain them.
const ALLOW: ReadonlyArray<string | RegExp> = [
  // Field keys and wire values shown as labels.
  /^(agent|user|internal|temperature|seed|stop|low|middle|high|streamable-http|http|stdio)$/,
  "max_tokens", "max_iterations", "max_context_tokens", "memory_quota_bytes", "memory_scopes",
  "max_concurrent_children", "top_p", "top_k", "frequency_penalty", "presence_penalty",
  /\btemperature\b/, // also the field a range message names
  // Placeholders that are data: example names, model ids, ranges, commands.
  /^(my-agent|anthropic|claude-opus-4-7|standard|medium|npx|ENV_NAME|deny-internal-http)$/,
  "Read, WebFetch, Memory, Channel", "doc/*, -doc/secret", "anthropic, openai, deepseek",
  "0–1", "≥1 (Anthropic/Gemini/Ollama)", "-2–2 (OpenAI/DeepSeek)", "END, \\n\\nHuman:", "WebFetch, Read",
  "-y, @scope/server, ${LOOMCYCLE_ROOT}", /^https:\/\/n8n\.example\.com\/mcp$/,
  "function run(input) {\n  return { final_text: \"…\" };\n}",
  // Identifiers passed into a message as values.
  "Bearer ${LOOMCYCLE_X_TOKEN}", "${LOOMCYCLE_X_TOKEN}", "LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO=1",
  "$cred:<name>", "${run.credentials.<name>}",
  // Fixture text, standing alone or as a value inside a message (a textarea's
  // prefilled value is a text node too).
  /\b(researcher|summarize|jobs|gate)(-copy)?\b/, "You research.", "Summarize.", "\"low\"",
  "Authorization", // the masked header's name, typed by the test
];

/** Untranslated text in the modal, outside def-fields' subtrees. */
function untranslated(host: HTMLElement): string[] {
  const m = host.querySelector(".library-modal");
  if (!m) throw new Error("no modal rendered");
  const copy = m.cloneNode(true) as HTMLElement;
  copy.querySelectorAll(".loomcycle-def-fields").forEach((e) => e.remove());
  return findUntranslatedText(copy, { allow: ALLOW });
}

describe("pseudo-locale", () => {
  it("TestEditModal_AgentCreateFormHasNoHardCodedEnglish", async () => {
    const el = await inLocale(modal({}), pseudo);
    // Open every optional row: the code-js body and a model candidate row.
    await type(el.querySelector("#lib-provider"), "code-js");
    await click(el.querySelector(".library-models-tier-header button"));
    expect(untranslated(el)).toEqual([]);
  });

  it("TestEditModal_AgentListSurfaceHasNoHardCodedEnglish", async () => {
    const el = await inLocale(modal({}), pseudo);
    await click(el.querySelectorAll("[role=tab]")[1]);
    expect(el.querySelector(".library-modal .loomcycle-def-fields")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestEditModal_AgentForkAndCloneHaveNoHardCodedEnglish", async () => {
    for (const mode of ["fork", "clone"] as const) {
      const el = await inLocale(modal({ mode, forkSource: staticAgent }), pseudo);
      if (mode === "fork") {
        expect(el.querySelector(".library-modal-bootstrap-hint")).not.toBeNull();
        expect(el.querySelector(".library-models-warning")).not.toBeNull();
      }
      expect(untranslated(el)).toEqual([]);
    }
  });

  it("TestEditModal_SkillCreateForkCloneHaveNoHardCodedEnglish", async () => {
    for (const mode of ["create", "fork", "clone"] as const) {
      const el = await inLocale(modal({ kind: "skill", mode, forkSource: mode === "create" ? undefined : skillRow }), pseudo);
      expect(untranslated(el)).toEqual([]);
    }
  });

  it("TestEditModal_McpCreateForkCloneHaveNoHardCodedEnglish", async () => {
    for (const mode of ["create", "fork", "clone"] as const) {
      const el = await inLocale(modal({ kind: "mcp-server", mode, forkSource: mode === "create" ? undefined : mcpRow }), pseudo);
      expect(el.querySelector(".library-radio-note")).not.toBeNull();
      expect(untranslated(el)).toEqual([]);
    }
  });

  it("TestEditModal_McpStdioTransportHasNoHardCodedEnglish", async () => {
    const el = await inLocale(modal({ kind: "mcp-server", stdioAllowed: true }), pseudo);
    await click(el.querySelector("input[value=stdio]"));
    expect(el.querySelector("#lib-mcp-command")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestEditModal_ValidationMessagesAreTranslated", async () => {
    const named = async (el: HTMLElement) => type(el.querySelector("#lib-name"), "n");
    const cases: Array<[string, ReactNode, (el: HTMLElement) => Promise<void>]> = [
      ["empty name", modal({}), async () => {}],
      ["name taken", modal({ existingNames: [takenEntry] }), async (el) => type(el.querySelector("#lib-name"), "researcher")],
      ["negative integer", modal({}), async (el) => { await named(el); await type(el.querySelector("#lib-max-tokens"), "-3"); }],
      ["code-js without code", modal({}), async (el) => { await named(el); await type(el.querySelector("#lib-provider"), "code-js"); }],
      ["half a tier row", modal({}), async (el) => {
        await named(el);
        await click(el.querySelector(".library-models-tier-header button"));
        await type(el.querySelector(".library-models-candidate-row input"), "p");
      }],
      ["out of range", modal({}), async (el) => { await named(el); await type(el.querySelector("#lib-samp-temperature"), "5"); }],
      ["not an integer", modal({}), async (el) => { await named(el); await type(el.querySelector("#lib-samp-top-k"), "1.5"); }],
      ["below minimum", modal({}), async (el) => { await named(el); await type(el.querySelector("#lib-samp-top-k"), "0"); }],
      ["too many stops", modal({}), async (el) => { await named(el); await type(el.querySelector("#lib-samp-stop"), "a,b,c,d,e,f,g,h,i"); }],
      ["empty skill body", modal({ kind: "skill" }), named],
      ["stdio without command", modal({ kind: "mcp-server", stdioAllowed: true }), async (el) => {
        await named(el);
        await click(el.querySelector("input[value=stdio]"));
      }],
      ["no url", modal({ kind: "mcp-server" }), named],
      ["bad protocol", modal({ kind: "mcp-server" }), async (el) => { await named(el); await type(el.querySelector("#lib-mcp-url"), "ftp://x"); }],
      ["masked header", modal({ kind: "mcp-server" }), async (el) => {
        await named(el);
        await type(el.querySelector("#lib-mcp-url"), "https://h.example/mcp");
        const kv = el.querySelectorAll(".library-header-row input");
        await type(kv[0], "Authorization");
        await type(kv[1], "Bearer ****");
      }],
    ];
    for (const [what, node, fill] of cases) {
      const el = await inLocale(node, pseudo);
      await fill(el);
      await submit(el);
      expect(el.querySelector(".modal-err"), what).not.toBeNull();
      expect(untranslated(el), what).toEqual([]);
    }
  });

  it("TestEditModal_RecognizedRefusalIsTranslated", async () => {
    const el = await inLocale(modal({ kind: "mcp-server" }), {
      ...pseudo,
      refusal: '422 Unprocessable Entity: {"code":"tool_refused","error":"transport stdio not allowed for dynamic registration"}',
    });
    await type(el.querySelector("#lib-name"), "n");
    await type(el.querySelector("#lib-mcp-url"), "https://h.example/mcp");
    await submit(el);
    expect(el.querySelector(".modal-err")?.textContent).toContain("LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO=1");
    expect(untranslated(el)).toEqual([]);
  });

  it("TestHookDefModal_CreateForkAndProblemHaveNoHardCodedEnglish", async () => {
    for (const p of [{ mode: "create" as const }, { mode: "fork" as const, forkSource: hookRow }, { mode: "fork" as const }]) {
      const el = await inLocale(<HookDefEditModal onClose={noop} onSaved={noop} {...p} />, pseudo);
      expect(untranslated(el)).toEqual([]);
    }
    const el = await inLocale(<HookDefEditModal mode="create" onClose={noop} onSaved={noop} />, pseudo);
    await type(el.querySelector("#lib-hook-name"), "gate");
    await submit(el);
    expect(el.querySelector(".modal-err")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });
});

// RFC JF: the server refuses new code from most callers, so the editors show
// the code and say why it cannot be changed.
describe("code authoring", () => {
  it("TestAgentModal_CodeIsReadOnlyForSomeoneWhoMayNotStoreIt", async () => {
    const source = { ...staticAgent, definition: { provider: "code-js", code_body: "function run() {}" } } as typeof staticAgent;
    for (const codeReadOnly of [true, false]) {
      const el = await inLocale(modal({ mode: "fork", forkSource: source, codeReadOnly }));
      expect(el.querySelector<HTMLTextAreaElement>("#lib-code-body")!.readOnly).toBe(codeReadOnly);
      expect(el.textContent!.includes("you may not store new or changed code")).toBe(codeReadOnly);
    }
  });
});

describe("English and Ukrainian", () => {
  it("TestEditModal_EnglishUnchangedWithoutAProvider", async () => {
    const el = await inLocale(modal({ mode: "fork", forkSource: staticAgent }));
    expect(el.querySelector("h3")?.textContent).toBe("Edit (fork) agent — forks from yaml");
    expect(el.querySelector(".library-models-warning")?.textContent).toBe(
      "⚠ This definition has custom tier name custom1 that this modal does not render. The substrate's overlay merge does a full replacement of models, so if any standard tier (low / middle / high) below has a candidate, those custom tiers will be dropped from the fork. Edit via yaml to preserve them.",
    );
    expect(el.querySelector(".library-form-row-checkbox")?.textContent?.trim()).toBe("Promote immediately (set as active version)");
    expect([...el.querySelectorAll(".modal-buttons button")].map((b) => b.textContent)).toEqual(["Cancel", "Save fork"]);

    const created = await inLocale(modal({}));
    await submit(created);
    expect(created.querySelector(".modal-err")?.textContent).toBe("Name is required.");
  });

  it("TestEditModal_UkrainianShowsTranslatedTitleAndButtons", async () => {
    const el = await inLocale(modal({ kind: "skill" }), { locale: "uk", catalogs: [uk] });
    expect(el.querySelector("h3")?.textContent).toBe("Створити навичку");
    expect([...el.querySelectorAll(".modal-buttons button")].map((b) => b.textContent)).toEqual(["Скасувати", "Створити"]);
  });
});

describe("catalog", () => {
  // checkCatalog's errors are asserted for the whole package in i18n.test.tsx;
  // its warnings (a term the glossary turned down) are this section's to keep at zero.
  for (const [lang, messages] of [["uk", ukMessages], ["ru", ruMessages]] as const) {
    it(`TestEditCatalog_${lang}_UsesNoTurnedDownTerm`, () => {
      const { warnings } = checkCatalog(en, messages, lang);
      expect(warnings.filter((w) => w.startsWith("edit.") || w.startsWith("hookEdit."))).toEqual([]);
    });
  }
});
