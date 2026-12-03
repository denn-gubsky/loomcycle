// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  LocaleScope,
  LoomcycleI18nProvider,
  buildState,
  defineBundle,
  formattersFor,
  makeT,
  pseudoBundle,
  pseudoLocalize,
  useErrorText,
  useFormat,
  useI18nState,
  useLocale,
  useT,
  type Catalog,
  type CatalogBundle,
} from "./index";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const en = {
  "tree.newFolder": "New folder",
  "tree.docCount": { one: "{count} document", other: "{count} documents" },
  "tree.moved": "Moved to {path}",
  "tree.danger": "Delete {name}?",
} as const satisfies Catalog;

const uk = defineBundle(en, "explorer", "uk", {
  "tree.newFolder": "Нова папка",
  "tree.docCount": {
    one: "{count} документ",
    few: "{count} документи",
    many: "{count} документів",
    other: "{count} документа",
  },
  "tree.moved": "Переміщено до {path}",
  "tree.danger": "Видалити {name}?",
});

const ru = defineBundle(en, "explorer", "ru", {
  "tree.newFolder": "Новая папка",
  "tree.docCount": {
    one: "{count} документ",
    few: "{count} документа",
    many: "{count} документов",
    other: "{count} документа",
  },
  "tree.moved": "Перемещено в {path}",
  "tree.danger": "Удалить {name}?",
});

// Compile-time checks: these lines must NOT type-check. `tsc --noEmit` (the
// package's typecheck, run in CI) fails if any of them starts compiling.
// @ts-expect-error a missing key
defineBundle(en, "explorer", "uk", { "tree.newFolder": "x", "tree.moved": "{path}", "tree.danger": "{name}" });
defineBundle(en, "explorer", "uk", {
  "tree.newFolder": "x",
  // @ts-expect-error a string where English has a plural
  "tree.docCount": "x",
  "tree.moved": "{path}",
  "tree.danger": "{name}",
});
defineBundle(en, "explorer", "uk", {
  ...uk.messages,
  // @ts-expect-error a key English does not have
  "tree.typo": "x",
});

const t = (locale: string, catalogs: CatalogBundle[] = [uk, ru], extra = {}) =>
  makeT(buildState({ locale, catalogs, ...extra }), "explorer", en);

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

describe("resolution", () => {
  it("TestResolve_ExactLocaleCatalogWins", () => {
    expect(t("uk")("tree.newFolder")).toBe("Нова папка");
    expect(t("ru")("tree.newFolder")).toBe("Новая папка");
  });

  it("TestResolve_RegionalTagFallsBackToBaseLanguage", () => {
    expect(t("uk-UA")("tree.newFolder")).toBe("Нова папка");
  });

  it("TestResolve_UnderscoreTagFindsTheCatalog", () => {
    expect(t("uk_UA")("tree.newFolder")).toBe("Нова папка");
    expect(norm(t("uk_UA")("tree.docCount", { count: 1234 }))).toBe("1 234 документи");
  });

  it("TestInterpolate_PrototypeNamesAreNotValues", () => {
    const tr = makeT(buildState({}), "x", { m: "{constructor} {toString}" } as Catalog);
    expect(tr.dynamic("m", "{constructor} {toString}", {})).toBe("{constructor} {toString}");
    expect(tr.dynamic("absent", "x")).toBe("x");
    expect(makeT(buildState({}), "x", {} as Catalog).dynamic("constructor", "fallback")).toBe("fallback");
  });

  it("TestResolve_UnknownLocaleFallsBackToEnglish", () => {
    expect(t("de")("tree.newFolder")).toBe("New folder");
  });

  it("TestResolve_OverrideBeatsCatalog", () => {
    expect(t("uk", [uk], { overrides: { "explorer.tree.newFolder": "Тека" } })("tree.newFolder")).toBe("Тека");
  });

  it("TestResolve_HostTranslateBeatsEverythingAndCanFallThrough", () => {
    const translate = (key: string) => (key === "explorer.tree.newFolder" ? "from host" : undefined);
    const tr = t("uk", [uk], { translate, overrides: { "explorer.tree.newFolder": "override" } });
    expect(tr("tree.newFolder")).toBe("from host");
    expect(tr("tree.moved", { path: "/a" })).toBe("Переміщено до /a");
  });

  it("TestResolve_HostTranslateGetsFullKeyVarsAndEnglish", () => {
    const translate = vi.fn(() => undefined);
    t("uk", [], { translate })("tree.moved", { path: "/x" });
    expect(translate).toHaveBeenCalledWith("explorer.tree.moved", {
      vars: { path: "/x" },
      english: "Moved to {path}",
      locale: "uk",
    });
  });

  it("TestResolve_LaterBundleReplacesEarlierOne", () => {
    const hostUk: CatalogBundle = { ...uk, messages: { ...uk.messages, "tree.newFolder": "Свій варіант" } };
    expect(t("uk", [uk, hostUk])("tree.newFolder")).toBe("Свій варіант");
  });

  it("TestResolve_DynamicKeyUsesGivenEnglishWhenNoCatalogHasIt", () => {
    expect(t("uk").dynamic("agentdef.max_iterations.label", "Max iterations")).toBe("Max iterations");
    const withIt = t("uk", [{ namespace: "explorer", locale: "uk", messages: { "agentdef.max_iterations.label": "Макс. ітерацій" } }]);
    expect(withIt.dynamic("agentdef.max_iterations.label", "Max iterations")).toBe("Макс. ітерацій");
  });

  it("TestResolve_MissingEverywhereShowsTheFullKey", () => {
    const tr = makeT(buildState({ locale: "uk" }), "explorer", {} as Catalog);
    expect(tr("nope" as never)).toBe("explorer.nope");
  });
});

describe("onMissing", () => {
  it("TestOnMissing_ReportsOncePerLocaleAndKeyAfterRender", async () => {
    const onMissing = vi.fn();
    const state = buildState({ locale: "uk", catalogs: [], onMissing });
    const tr = makeT(state, "explorer", en);
    tr("tree.newFolder");
    tr("tree.newFolder");
    tr("tree.moved", { path: "/" });
    // Deferred: a handler that sets state must not run during render.
    expect(onMissing).not.toHaveBeenCalled();
    await Promise.resolve();
    expect(onMissing.mock.calls).toEqual([
      ["explorer.tree.newFolder", "uk"],
      ["explorer.tree.moved", "uk"],
    ]);
  });

  it("TestOnMissing_NotCalledForEnglish", () => {
    const onMissing = vi.fn();
    makeT(buildState({ locale: "en-GB", onMissing }), "explorer", en)("tree.newFolder");
    expect(onMissing).not.toHaveBeenCalled();
  });

  it("TestOnMissing_ProviderReRenderDoesNotReportAgain", async () => {
    const onMissing = vi.fn();
    function Probe({ n }: { n: number }) {
      return <span data-n={n}>{useT("explorer", en)("tree.newFolder")}</span>;
    }
    // Inline props, as a host writes them: a new catalogs array and a new
    // handler on every render.
    const tree = (n: number) => (
      <LoomcycleI18nProvider locale="uk" catalogs={[]} onMissing={(k, l) => onMissing(k, l)}>
        <Probe n={n} />
      </LoomcycleI18nProvider>
    );
    render(tree(1));
    act(() => root!.render(tree(2)));
    act(() => root!.render(tree(3)));
    await act(async () => {});
    expect(onMissing.mock.calls).toEqual([["explorer.tree.newFolder", "uk"]]);
  });
});

describe("plurals", () => {
  const cases: Array<[string, number, string]> = [
    ["uk", 1, "1 документ"],
    ["uk", 2, "2 документи"],
    ["uk", 5, "5 документів"],
    ["uk", 11, "11 документів"],
    ["uk", 21, "21 документ"],
    ["uk", 22, "22 документи"],
    ["uk", 25, "25 документів"],
    ["uk", 1.5, "1,5 документа"],
    ["ru", 1, "1 документ"],
    ["ru", 3, "3 документа"],
    ["ru", 5, "5 документов"],
    ["ru", 11, "11 документов"],
    ["ru", 21, "21 документ"],
    ["ru", 24, "24 документа"],
    ["ru", 1.5, "1,5 документа"],
    ["en", 0, "0 documents"],
    ["en", 1, "1 document"],
    ["en", 2, "2 documents"],
  ];
  it.each(cases)("TestPlural_%s_%s_SelectsTheCldrForm", (locale, count, want) => {
    expect(t(locale)("tree.docCount", { count })).toBe(want);
  });

  it("TestPlural_CountIsFormattedInTheLocale", () => {
    expect(norm(t("uk")("tree.docCount", { count: 1234 }))).toBe("1 234 документи");
    expect(t("en")("tree.docCount", { count: 1234 })).toBe("1,234 documents");
  });

  it("TestPlural_EnglishFallbackIsPluralizedAsEnglish", () => {
    // No Ukrainian catalog: the English message is chosen by English rules.
    // By Ukrainian rules 21 is "one", which would print "21 document".
    expect(t("uk", [])("tree.docCount", { count: 3 })).toBe("3 documents");
    expect(t("uk", [])("tree.docCount", { count: 21 })).toBe("21 documents");
  });

  it("TestPlural_BaseLanguageCatalogUsesItsOwnRules", () => {
    expect(t("uk-UA")("tree.docCount", { count: 21 })).toBe("21 документ");
  });
});

describe("interpolation", () => {
  it("TestInterpolate_StringValueIsNeverParsedAsHtml", () => {
    function Probe() {
      const tr = useT("explorer", en);
      return <p>{tr("tree.danger", { name: "<img src=x onerror=alert(1)>" })}</p>;
    }
    const el = render(<Probe />);
    expect(el.querySelector("img")).toBeNull();
    expect(el.textContent).toBe("Delete <img src=x onerror=alert(1)>?");
  });

  it("TestInterpolate_UnknownPlaceholderStaysVisible", () => {
    expect(t("en")("tree.moved")).toBe("Moved to {path}");
  });

  it("TestRich_InsertsReactNodes", () => {
    function Probe() {
      const tr = useT("explorer", en);
      return <p>{tr.rich("tree.moved", { path: <code>/kb/docs</code> })}</p>;
    }
    const el = render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <Probe />
      </LoomcycleI18nProvider>,
    );
    expect(el.querySelector("code")?.textContent).toBe("/kb/docs");
    expect(el.textContent).toBe("Переміщено до /kb/docs");
  });

  it("TestRich_HostBridgeNeverReceivesReactElements", () => {
    const translate = vi.fn(() => undefined);
    function Probe() {
      const tr = useT("explorer", en);
      return <p>{tr.rich("tree.moved", { path: <code>x</code>, extra: "s" })}</p>;
    }
    render(
      <LoomcycleI18nProvider translate={translate}>
        <Probe />
      </LoomcycleI18nProvider>,
    );
    expect(translate).toHaveBeenCalledWith("explorer.tree.moved", {
      vars: { extra: "s" },
      english: "Moved to {path}",
      locale: "en",
    });
  });
});

describe("provider", () => {
  function Label() {
    const tr = useT("explorer", en);
    const { locale } = useLocale();
    return (
      <span data-locale={locale}>
        {tr("tree.newFolder")}
      </span>
    );
  }

  it("TestProvider_NoProviderRendersEnglish", () => {
    expect(render(<Label />).textContent).toBe("New folder");
  });

  it("TestProvider_NestedInheritsLocaleAndAddsCatalogs", () => {
    const el = render(
      <LoomcycleI18nProvider locale="uk">
        <LoomcycleI18nProvider catalogs={[uk]}>
          <Label />
        </LoomcycleI18nProvider>
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toBe("Нова папка");
    expect(el.querySelector("span")?.getAttribute("data-locale")).toBe("uk");
  });

  it("TestProvider_InnerLocaleWinsOverOuter", () => {
    const el = render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk, ru]}>
        <LocaleScope locale="ru">
          <Label />
        </LocaleScope>
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toBe("Новая папка");
  });

  it("TestLocaleScope_WithoutPropsKeepsOuterState", () => {
    const el = render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <LocaleScope>
          <Label />
        </LocaleScope>
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toBe("Нова папка");
  });

  it("TestUseErrorText_HostFormatterThenFallback", () => {
    function Probe() {
      const text = useErrorText();
      return (
        <>
          <i>{text(new Error("plan_required"))}</i>
          <b>{text(new Error("boom"))}</b>
        </>
      );
    }
    const formatError = (e: unknown) => (e instanceof Error && e.message === "plan_required" ? "Потрібен план" : undefined);
    const el = render(
      <LoomcycleI18nProvider formatError={formatError}>
        <Probe />
      </LoomcycleI18nProvider>,
    );
    expect(el.querySelector("i")?.textContent).toBe("Потрібен план");
    expect(el.querySelector("b")?.textContent).toBe("boom");
  });

  it("TestProvider_InlinePropsKeepTheContextStable", () => {
    const seen = new Set<unknown>();
    function Probe() {
      seen.add(useI18nState());
      return null;
    }
    const tree = () => (
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]} overrides={{ "explorer.a": "b" }} translate={() => undefined}>
        <Probe />
      </LoomcycleI18nProvider>
    );
    render(tree());
    act(() => root!.render(tree()));
    expect(seen.size).toBe(1);
  });

  it("TestProvider_LatestTranslateIsCalled", () => {
    function Probe() {
      return <span>{useT("explorer", en)("tree.newFolder")}</span>;
    }
    const tree = (word: string) => (
      <LoomcycleI18nProvider locale="uk" translate={() => word}>
        <Probe />
      </LoomcycleI18nProvider>
    );
    const el = render(tree("one"));
    act(() => root!.render(tree("two")));
    expect(el.textContent).toBe("two");
  });

  it("TestUseErrorText_FormatterGetsTheLocale", () => {
    const formatError = vi.fn(() => undefined);
    function Probe() {
      return <span>{useErrorText()(new Error("x"))}</span>;
    }
    render(
      <LoomcycleI18nProvider locale="ru" formatError={formatError}>
        <Probe />
      </LoomcycleI18nProvider>,
    );
    expect(formatError).toHaveBeenCalledWith(expect.any(Error), { locale: "ru" });
  });

  it("TestUseFormat_UsesTheProviderTimeZone", () => {
    function Probe() {
      return <span>{useFormat().time(Date.UTC(2026, 0, 15, 12, 0))}</span>;
    }
    const el = render(
      <LoomcycleI18nProvider locale="uk" timeZone="Europe/Kyiv">
        <Probe />
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toBe("14:00");
  });

  it("TestUseFormat_FollowsTheProviderLocale", () => {
    function Probe() {
      return <span>{useFormat().number(1234.5)}</span>;
    }
    const el = render(
      <LoomcycleI18nProvider locale="uk">
        <Probe />
      </LoomcycleI18nProvider>,
    );
    expect(norm(el.textContent ?? "")).toBe("1 234,5");
  });
});

describe("shared context across copies", () => {
  it("TestContext_TwoModuleCopiesShareOneContext", async () => {
    // A host can end up with two copies of the core (each nested under a
    // different package). Load a second, fresh copy of the module graph and
    // check a provider from one copy reaches a reader from the other.
    vi.resetModules();
    const copyB = await import("./index");
    expect(copyB.useT).not.toBe(useT);
    function ReaderFromB() {
      return <span>{copyB.useT("explorer", en)("tree.newFolder")}</span>;
    }
    const el = render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <ReaderFromB />
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toBe("Нова папка");
  });
});

// Intl separates groups with a no-break or narrow no-break space depending on
// the ICU version; tests compare with plain spaces so they hold on any Node.
function norm(s: string): string {
  return s.replace(/[  ]/g, " ");
}

describe("formatters", () => {
  const at = new Date(Date.UTC(2026, 11, 3, 14, 5));
  it("TestFormat_NumbersPercentCompactBytes", () => {
    const fuk = formattersFor("uk");
    const fru = formattersFor("ru");
    const fen = formattersFor("en");
    expect(norm(fuk.number(1234567.5))).toBe("1 234 567,5");
    expect(fen.number(1234567.5)).toBe("1,234,567.5");
    expect(norm(fru.percent(0.125))).toBe("12,5 %");
    expect(norm(fuk.percent(0.125))).toBe("12,5%");
    expect(norm(fuk.compact(12345))).toBe("12,3 тис.");
    expect(norm(fru.compact(12345))).toBe("12,3 тыс.");
    expect(norm(fuk.bytes(512))).toBe("512 Б");
    expect(norm(fuk.bytes(1536))).toBe("1,5 кБ");
    expect(norm(fru.bytes(3 * 1024 * 1024))).toBe("3 МБ");
  });

  it("TestFormat_RelativeTime", () => {
    const now = at.getTime();
    expect(formattersFor("uk").relative(now - 3 * 60_000, now)).toBe("3 хвилини тому");
    expect(formattersFor("ru").relative(now - 3 * 60_000, now)).toBe("3 минуты назад");
    expect(formattersFor("en").relative(now - 86_400_000, now)).toBe("yesterday");
    expect(formattersFor("en").relative(now + 2 * 3600_000, now)).toBe("in 2 hours");
  });

  it("TestFormat_List", () => {
    expect(formattersFor("uk").list(["a", "b", "c"])).toBe("a, b і c");
    expect(formattersFor("ru").list(["a", "b", "c"])).toBe("a, b и c");
    expect(formattersFor("en").list(["a", "b"], "disjunction")).toBe("a or b");
  });

  it("TestFormat_DatesUseTheLocaleOrder", () => {
    // Time zones differ between machines; assert the locale's shape, not a zone.
    expect(formattersFor("uk").date(at, "short")).toMatch(/^\d{2}\.\d{2}\.\d{2}$/);
    expect(formattersFor("ru").date(at, "short")).toMatch(/^\d{2}\.\d{2}\.\d{4}$/);
    expect(formattersFor("en").date(at, "short")).toMatch(/^\d{1,2}\/\d{1,2}\/\d{2}$/);
  });

  it("TestFormat_BytesCarryAtTheUnitBoundary", () => {
    expect(formattersFor("en").bytes(1048575)).toBe("1 MB");
    expect(formattersFor("en").bytes(1023)).toBe("1,023 byte");
  });

  it("TestFormat_RelativeRoundsUpIntoTheNextUnit", () => {
    const now = at.getTime();
    const en = formattersFor("en");
    expect(en.relative(now - 59.6 * 1000, now)).toBe("1 minute ago");
    expect(en.relative(now - 59.6 * 60_000, now)).toBe("1 hour ago");
    expect(en.relative(now - 23.6 * 3600_000, now)).toBe("yesterday");
    expect(en.relative(now - 10 * 86_400_000, now)).toBe("last week");
    expect(en.relative(now - 400 * 86_400_000, now)).toBe("last year");
  });

  it("TestFormat_InvalidDateRendersInsteadOfThrowing", () => {
    const f = formattersFor("uk");
    expect(f.date("not a date")).toBe("not a date");
    expect(f.dateTime(new Date(NaN))).toBe("");
    expect(f.relative("garbage")).toBe("garbage");
  });

  it("TestFormat_UnknownTimeZoneDegrades", () => {
    expect(() => formattersFor("en", "Mars/Olympus").date(at)).not.toThrow();
  });

  it("TestFormat_BadLocaleTagDegradesToEnglish", () => {
    expect(formattersFor("not a tag!").number(1234)).toBe("1,234");
  });
});

describe("pseudo-locale", () => {
  it("TestPseudo_NoPlainAsciiWordsButPlaceholdersKept", () => {
    const p = pseudoLocalize(en);
    const text = p["tree.moved"] as string;
    expect(text.startsWith("[") && text.endsWith("]")).toBe(true);
    expect(text).toContain("{path}");
    expect(text.replace("{path}", "")).not.toMatch(/[A-Za-z]{2,}/);
    expect(text.length).toBeGreaterThan(("Moved to {path}".length * 1.3) | 0);
  });

  it("TestPseudo_BundleRendersThroughTheProvider", () => {
    expect(t("en-XA", [pseudoBundle("explorer", en)])("tree.docCount", { count: 2 })).toMatch(/^\[2 ðöçúɱéñţš ·+\]$/);
  });
});
