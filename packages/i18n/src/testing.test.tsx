// @vitest-environment happy-dom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { describe, expect, it } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, useT, type Catalog } from "./index";
import { checkCatalog, findUntranslatedText } from "./testing";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const en: Catalog = {
  save: "Save",
  count: { one: "{count} run", other: "{count} runs" },
  moved: "Moved to {path}",
  proto: "MCP",
  ratio: "{used} / {limit}",
};

const goodUk: Catalog = {
  save: "Зберегти",
  count: { one: "{count} запуск", few: "{count} запуски", many: "{count} запусків", other: "{count} запуску" },
  moved: "Переміщено до {path}",
  proto: "MCP",
  ratio: "{used} / {limit}",
};

describe("checkCatalog", () => {
  it("TestCheckCatalog_CleanTranslationHasNoErrors", () => {
    expect(checkCatalog(en, goodUk, "uk")).toEqual({ errors: [], warnings: [] });
  });

  it("TestCheckCatalog_ReportsEachDefect", () => {
    const bad: Catalog = {
      save: "Save", // still English
      count: { one: "{count} запуск", other: "{count} запуску" }, // few, many missing
      moved: "Переміщено", // {path} dropped
      ratio: "{used} з {limt}", // typo'd placeholder
      extra: "зайве", // not in English
      // proto missing
    };
    const { errors } = checkCatalog(en, bad, "uk");
    expect(errors).toEqual(
      expect.arrayContaining([
        "extra: not in the English catalog",
        "proto: missing",
        'save: still English ("Save")',
        'count: plural form "few" missing for uk',
        'count: plural form "many" missing for uk',
        'moved: placeholder {path} missing in "Переміщено"',
        'ratio: placeholder {limit} missing in "{used} з {limt}"',
        "ratio: placeholder {limt} is not in the English message",
      ]),
    );
  });

  it("TestCheckCatalog_ShapeMismatchIsAnError", () => {
    const { errors } = checkCatalog(en, { ...goodUk, count: "{count} запусків" }, "uk");
    expect(errors).toContain("count: English is a plural, the translation is not");
  });

  it("TestCheckCatalog_GlossaryTurnedDownTermIsAWarning", () => {
    const { errors, warnings } = checkCatalog({ f: "New folder" }, { f: "Нова тека" }, "uk");
    expect(errors).toEqual([]);
    expect(warnings).toEqual(['f: "тека" was turned down in the glossary; use "папка"']);
  });

  it("TestCheckCatalog_TurnedDownTermMatchesOnlyAtAWordStart", () => {
    // «бібліотека» (library) holds «тека» (folder, turned down) inside it.
    const ok = checkCatalog({ f: "Library" }, { f: "Бібліотека «тека»-ні" }, "uk");
    expect(ok.warnings).toEqual(['f: "тека" was turned down in the glossary; use "папка"']);
    expect(checkCatalog({ f: "Library" }, { f: "Бібліотека" }, "uk").warnings).toEqual([]);
    // A stem still matches its inflected forms.
    expect(checkCatalog({ f: "Outdated" }, { f: "Неактуальні" }, "uk").warnings).toHaveLength(1);
  });

  it("TestCheckCatalog_PluralCopiedFromEnglishIsStillEnglish", () => {
    const copied = { ...goodUk, count: { one: "{count} run", few: "{count} runs", many: "{count} runs", other: "{count} runs" } };
    expect(checkCatalog(en, copied, "uk").errors).toEqual(['count: still English ("{count} run")']);
  });

  it("TestCheckCatalog_PrototypeKeyIsNotInEnglish", () => {
    const { errors } = checkCatalog(en, { ...goodUk, constructor: "x" } as Catalog, "uk");
    expect(errors).toContain("constructor: not in the English catalog");
  });

  it("TestCheckCatalog_SameAsEnglishAllowlist", () => {
    expect(checkCatalog({ name: "loomcycle" }, { name: "loomcycle" }, "ru", { sameAsEnglish: ["name"] }).errors).toEqual([]);
  });
});

describe("findUntranslatedText", () => {
  const en2 = { title: "Documents", hint: "Search documents" } as const;
  function View() {
    const t = useT("demo", en2);
    return (
      <section>
        <h2>{t("title")}</h2>
        <input placeholder={t("hint")} aria-label="Search box" />
        <button>Refresh</button>
        <input type="submit" value="Send" />
        <p aria-description="Extra help" />
        <code>max_iterations</code>
        <span data-i18n-ignore>agent-name</span>
        <span>kb/docs/architecture</span>
      </section>
    );
  }

  it("TestFindUntranslated_ReportsLiteralsInPseudoLocale", () => {
    const host = document.createElement("div");
    const root = createRoot(host);
    act(() =>
      root.render(
        <LoomcycleI18nProvider locale="en-XA" catalogs={[pseudoBundle("demo", en2)]}>
          <View />
        </LoomcycleI18nProvider>,
      ),
    );
    const found = findUntranslatedText(host, { allow: [/kb\/docs\/\w+/] });
    act(() => root.unmount());
    expect(found).toEqual(["Refresh", 'aria-label="Search box"', 'value="Send"', 'aria-description="Extra help"']);
  });
});
