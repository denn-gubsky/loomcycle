// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, type Catalog } from "@loomcycle/i18n";
import { checkCatalog, findUntranslatedText } from "@loomcycle/i18n/testing";
import { FoldedFieldList } from "./FoldedFieldList";
import { HookEntryList } from "./components/HookControls";
import { NAMESPACE, SAME_AS_ENGLISH, en } from "./i18n/en";
import { registryMessages } from "./i18n/registry";
import * as ukSrc from "./i18n/uk";
import * as ruSrc from "./i18n/ru";
import uk from "./locales/uk";
import ru from "./locales/ru";
import { entryProblem, entryProblemOf } from "./lib/hooks";
import { agentDefRegistry } from "./registries/agentdef";
import { hookDefRegistry } from "./registries/hookdef";
import type { DefRegistry, FieldSpec } from "./types";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const registries = [agentDefRegistry, hookDefRegistry];
const registryEnglish: Catalog = Object.assign({}, ...registries.map(registryMessages));
// Texts legitimately the same in every language: a placeholder is often an
// example value or an identifier ("anthropic", "14d"); Top-p / Top-k are the
// parameters' names; "open" is the wire value a fail mode defaults to.
const sameInEveryLanguage = [
  ...Object.keys(registryEnglish).filter((k) => k.endsWith(".placeholder")),
  "agentdef.sampling.top_p.label",
  "agentdef.sampling.top_k.label",
  "hookdef.fail_mode.unsetMeans",
];

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
});

function render(node: ReactNode): HTMLElement {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  act(() => root!.render(node));
  return host;
}

const allGroups = (reg: DefRegistry) => reg.groups.map((g) => g.id ?? g.name);

describe("catalogs", () => {
  for (const [lang, src] of [["uk", ukSrc], ["ru", ruSrc]] as const) {
    it(`TestCatalog_${lang}_ChromeMatchesEnglish`, () => {
      const { errors } = checkCatalog(en, src.chrome, lang, { sameAsEnglish: SAME_AS_ENGLISH });
      expect(errors).toEqual([]);
    });

    it(`TestCatalog_${lang}_CoversBothRegistries`, () => {
      const { errors } = checkCatalog(registryEnglish, src.registry, lang, { sameAsEnglish: sameInEveryLanguage });
      expect(errors).toEqual([]);
    });
  }

  it("TestCatalog_BundlesCarryTheNamespaceAndEveryKey", () => {
    for (const b of [uk, ru]) {
      expect(b.namespace).toBe(NAMESPACE);
      expect(Object.keys(b.messages).length).toBe(Object.keys(en).length + Object.keys(registryEnglish).length);
    }
  });
});

describe("rendering", () => {
  it("TestFoldedList_EnglishUnchangedWithoutProvider", () => {
    const el = render(<FoldedFieldList registry={hookDefRegistry} value={{}} onChange={() => {}} defaultOpenGroups={allGroups(hookDefRegistry)} />);
    expect(el.textContent).toContain("What it answers");
    expect(el.textContent).toContain("Fail mode");
    expect(el.querySelector("input[type=search]")?.getAttribute("placeholder")).toBe("Search parameters…");
  });

  it("TestFoldedList_RendersTheLocaleProps", () => {
    const el = render(
      <FoldedFieldList locale="uk" catalogs={[uk]} registry={hookDefRegistry} value={{}} onChange={() => {}}
        defaultOpenGroups={allGroups(hookDefRegistry)} />,
    );
    expect(el.textContent).toContain(ukSrc.registry["hookdef.group.event.name"] as string);
    expect(el.textContent).toContain(ukSrc.registry["hookdef.fail_mode.label"] as string);
    expect(el.textContent).not.toContain("What it answers");
    expect(el.querySelector("input[type=search]")?.getAttribute("placeholder")).toBe(ukSrc.chrome["list.search"]);
  });

  it("TestFoldedList_NestedFieldUsesItsPath", () => {
    const el = render(
      <LoomcycleI18nProvider locale="ru" catalogs={[ru]}>
        <FoldedFieldList registry={hookDefRegistry} value={{ body: { kind: "http" } }} onChange={() => {}} defaultOpenGroups={["body"]} />
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toContain(ruSrc.registry["hookdef.body.url.label"] as string);
    expect(el.textContent).toContain(ruSrc.registry["hookdef.body.url.hint"] as string);
  });

  it("TestFoldedList_DefaultOpenGroupsAcceptsEnglishNames", () => {
    // @loomcycle/library passes names written before groups had ids.
    const el = render(<FoldedFieldList registry={hookDefRegistry} value={{}} onChange={() => {}} defaultOpenGroups={["Failure"]} />);
    expect(el.textContent).toContain("Timeout (ms)");
  });

  it("TestFoldedList_SearchMatchesTheTranslatedLabel", () => {
    const el = render(
      <FoldedFieldList locale="uk" catalogs={[uk]} registry={hookDefRegistry} value={{}} onChange={() => {}} />,
    );
    const label = ukSrc.registry["hookdef.timeout_ms.label"] as string;
    const search = el.querySelector("input[type=search]") as HTMLInputElement;
    act(() => {
      const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
      set.call(search, label.slice(0, 6));
      search.dispatchEvent(new Event("input", { bubbles: true }));
    });
    expect(el.querySelectorAll(".lc-df-row").length).toBe(1);
    expect(el.textContent).toContain(label);
  });

  it("TestFoldedList_UnknownKindRendersItsOwnEnglish", async () => {
    const onMissing = vi.fn();
    const custom: DefRegistry = {
      kind: "widgetdef",
      groups: [{ id: "main", name: "Main" }],
      fields: [{ key: "size", label: "Size", group: "main", type: "int", hint: "How big it is." }],
    };
    const el = render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]} onMissing={onMissing}>
        <FoldedFieldList registry={custom} value={{}} onChange={() => {}} defaultOpenGroups={["main"]} />
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toContain("Size");
    expect(el.textContent).toContain("How big it is.");
    // The chrome around it is still Ukrainian.
    expect(el.textContent).toContain(ukSrc.chrome["row.inherited"]);
    await act(async () => {});
    expect(onMissing).toHaveBeenCalledWith("def-fields.widgetdef.size.label", "uk");
  });
});

// The values a select offers are wire values (low / medium / high, open /
// closed, event names): identifiers, shown as written in every language.
function wireValues(fields: readonly FieldSpec[]): string[] {
  return fields.flatMap((f) => [...(f.options ?? []), ...wireValues(f.fields ?? [])]);
}

// A row's label carries its field key as a tooltip: an identifier too.
function fieldKeys(fields: readonly FieldSpec[]): string[] {
  return fields.flatMap((f) => [`title="${f.key}"`, ...fieldKeys(f.fields ?? [])]);
}

describe("pseudo-locale", () => {
  for (const reg of registries) {
    it(`TestPseudo_${reg.kind}_EveryVisibleTextGoesThroughACatalog`, () => {
      const messages = { ...en, ...registryMessages(reg) } as Catalog;
      const values = new Set([...wireValues(reg.fields), ...fieldKeys(reg.fields)]);
      const el = render(
        <LoomcycleI18nProvider locale="en-XA" catalogs={[pseudoBundle(NAMESPACE, messages)]}>
          <FoldedFieldList registry={reg} value={{ hooks: { pre: ["gate", { name: "w", url: "https://x" }] } }}
            onChange={() => {}} defaultOpenGroups={allGroups(reg)} />
        </LoomcycleI18nProvider>,
      );
      const found = findUntranslatedText(el, {
        allow: [/^https:\/\/…$/, /^https:\/\/x$/, /^gate$/, /^w$/],
      }).filter((s) => !values.has(s));
      expect(found).toEqual([]);
    });
  }
});

describe("hook problems", () => {
  it("TestProblem_EnglishStringsUnchanged", () => {
    expect(entryProblem({ name: "", url: "https://x" })).toBe("webhook: a name is required");
    expect(entryProblem({ name: "a", url: "https://x", headers: { Host: "h" } })).toBe("header Host is set by the call itself");
    expect(entryProblem("gate@0")).toBe("the version after @ must be a positive number");
    expect(entryProblem("gate")).toBeNull();
  });

  it("TestProblem_StructuredFormNestsTheInnerProblem", () => {
    expect(entryProblemOf({ name: "a b", url: "https://x" })).toEqual({
      key: "problem.webhook",
      inner: { key: "problem.nameChars" },
    });
  });

  it("TestProblem_EditorShowsItTranslated", () => {
    const el = render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <HookEntryList entries={[{ name: "", url: "https://x" }]} onChange={() => {}} />
      </LoomcycleI18nProvider>,
    );
    const want = ukSrc.chrome["problem.webhook"].replace("{problem}", ukSrc.chrome["problem.nameRequired"]);
    expect(el.querySelector(".lc-df-error")?.textContent).toBe(want);
  });
});

// RFC JF: the server refuses new code from most callers. The code stays
// readable, can be taken out, and the row says why it cannot be changed.
describe("code fields", () => {
  it("TestFoldedFieldList_CodeIsReadOnlyForSomeoneWhoMayNotStoreIt", () => {
    const code = "function f() {}";
    const cases: Array<[DefRegistry, Record<string, unknown>]> = [
      [agentDefRegistry, { code_body: code, system_prompt: "s" }],
      [hookDefRegistry, { description: "d", body: { kind: "code-js", code } }],
    ];
    for (const [registry, value] of cases) {
      for (const codeReadOnly of [true, false]) {
        const el = render(<FoldedFieldList registry={registry} value={value} onChange={() => {}} codeReadOnly={codeReadOnly} />);
        const locked = [...el.querySelectorAll("textarea")].filter((x) => x.readOnly).map((x) => x.value);
        expect(locked).toEqual(codeReadOnly ? [code] : []);
        expect(el.querySelectorAll("[role=note]").length).toBe(codeReadOnly ? 1 : 0);
        if (codeReadOnly) {
          const row = el.querySelector("[role=note]")!.closest(".lc-df-row")!;
          expect(row.querySelector<HTMLButtonElement>(".lc-df-reset")!.disabled).toBe(false);
        }
        act(() => root?.unmount());
      }
    }
  });
});
