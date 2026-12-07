// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE, type Catalog } from "@loomcycle/i18n";
import { checkCatalog, findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, SAME_AS_ENGLISH, en, sections } from "./en";
import { messages as ukMessages } from "./uk";
import { messages as ruMessages } from "./ru";
import uk from "./locales/uk";
import ru from "./locales/ru";
import I18nRoot from "./I18nRoot";
import { COOKIE_NAME, STORAGE_KEY, initialLanguage, languageCookie, preferredLanguage, saveLanguage } from "./language";
import { NAV_GROUPS, NAV_ITEMS, visibleNavTree } from "../components/navItems";
import Layout from "../components/Layout";
import SidebarNav from "../components/SidebarNav";
import LanguageMenu from "../components/LanguageMenu";
import AccountMenu from "../components/AccountMenu";
import OpenModeBanner from "../components/OpenModeBanner";
import { OAuthReauthNotice } from "../components/OAuthReauthBanner";
import ErrorNotice from "../components/ErrorNotice";
import { ApiError } from "../lib/apiError";
import { CollapseButton, DetailHeader, PaneRail, TreeItem } from "../components/console/parts";
import type { Principal } from "../api";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
  localStorage.clear();
  document.documentElement.lang = "en";
});

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(node));
  await settle();
  return host;
}

// The shell in the pseudo-locale: every catalog string comes out accented, so
// a plain English word left on the page is a literal nobody extracted.
const pseudo = (node: ReactNode) => (
  <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
    {node}
  </LoomcycleI18nProvider>
);

const admin: Principal = {
  tenant_id: "acme",
  subject: "ops",
  scopes: ["substrate:admin"],
  is_admin: true,
  legacy: false,
  auth: { gate: "password" },
};

// A server that answers the shell's own reads; every other route is a 404, so
// the banners that poll stay hidden unless a test asks for them.
function stubServer(principal: Principal) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url === "/v1/_me") return json(principal);
      if (url === "/healthz") return json({ status: "ok", version: "v1.178.0" });
      if (url.startsWith("/v1/_users")) return json({ users: [{ user_id: "alice", running_count: 0, total_count: 3 }] });
      if (url === "/v1/_tenants") return json({ tenants: [{ tenant: "acme", runs: 2 }] });
      if (url === "/v1/_state") return json({ state: "running", paused_runs_count: 0 });
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

describe("catalogs", () => {
  it("TestCatalog_SectionsDefineDisjointKeys", () => {
    const total = Object.values(sections)
      .map((s) => Object.keys(s).length)
      .reduce((a, b) => a + b, 0);
    expect(Object.keys(en).length).toBe(total);
  });

  for (const [lang, messages] of [
    ["uk", ukMessages],
    ["ru", ruMessages],
  ] as const) {
    it(`TestCatalog_${lang}_MatchesEnglish`, () => {
      const { errors } = checkCatalog(en, messages as Catalog, lang, { sameAsEnglish: SAME_AS_ENGLISH });
      expect(errors).toEqual([]);
    });
  }

  it("TestCatalog_NavCoversEveryPageAndGroup", () => {
    for (const it of NAV_ITEMS) expect(en[`nav.item.${it.id}`]).toBe(it.label);
    for (const g of NAV_GROUPS) expect(en[`nav.group.${g.key}`]).toBe(g.label);
  });

  it("TestCatalog_BundlesCarryTheNamespaceAndEveryKey", () => {
    for (const b of [uk, ru]) {
      expect(b.namespace).toBe(NAMESPACE);
      expect(Object.keys(b.messages).sort()).toEqual(Object.keys(en).sort());
    }
  });
});

describe("the language preference", () => {
  const memory = () => {
    const m = new Map<string, string>();
    return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v) };
  };

  it("TestInitialLanguage_TheChoiceWinsOverTheBrowser", () => {
    const store = memory();
    store.setItem(STORAGE_KEY, "en");
    expect(initialLanguage(store, ["uk-UA", "uk"])).toBe("en");
    store.setItem(STORAGE_KEY, "ru");
    expect(initialLanguage(store, ["uk"])).toBe("ru");
  });

  it("TestInitialLanguage_FollowsTheBrowserWhenNothingIsChosen", () => {
    expect(initialLanguage(null, ["uk-UA", "en-US"])).toBe("uk");
    expect(initialLanguage(memory(), ["de-DE", "RU", "uk"])).toBe("ru");
    const store = memory();
    store.setItem(STORAGE_KEY, "de"); // not a language the UI has: no choice
    expect(initialLanguage(store, ["uk"])).toBe("uk");
  });

  it("TestInitialLanguage_IsEnglishWhenTheBrowserPrefersNoneOfOurs", () => {
    expect(initialLanguage(null, [])).toBe("en");
    expect(initialLanguage(memory(), ["de-DE", "fr"])).toBe("en");
    expect(preferredLanguage(["en-GB", "uk"])).toBe("en");
  });

  it("TestSaveLanguage_StoresItSetsTheCookieAndHtmlLang", () => {
    const store = memory();
    saveLanguage("ru", store, document);
    expect(store.getItem(STORAGE_KEY)).toBe("ru");
    expect(document.cookie).toContain(`${COOKIE_NAME}=ru`);
    expect(document.documentElement.lang).toBe("ru");
  });

  it("TestLanguageCookie_IsSiteWideAndLasting", () => {
    expect(languageCookie("uk")).toBe("loomcycle.lang=uk; Path=/; Max-Age=31536000; SameSite=Lax");
  });

  it("TestSaveLanguage_StorageRefusedStillSwitchesThePage", () => {
    const refusing = {
      getItem: () => null,
      setItem: () => {
        throw new Error("blocked");
      },
    };
    expect(() => saveLanguage("uk", refusing, document)).not.toThrow();
    expect(document.documentElement.lang).toBe("uk");
  });
});

describe("switching the language", () => {
  beforeEach(() => stubServer(admin));

  it("TestLanguageMenu_SwitchesTheShellToUkrainianAndRemembersIt", async () => {
    const el = await render(
      <I18nRoot>
        <MemoryRouter initialEntries={["/run"]}>
          <LanguageMenu />
          <SidebarNav tree={visibleNavTree(true, true, undefined)} collapsed={false} />
        </MemoryRouter>
      </I18nRoot>,
    );
    expect(el.textContent).toContain("new run");
    const select = el.querySelector("select")!;
    await act(async () => {
      select.value = "uk";
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });
    // The bundles are dynamic imports; the page moves once they have all loaded.
    await vi.waitFor(() => expect(el.textContent).toContain("новий запуск"), { timeout: 10_000 });
    expect(el.textContent).not.toContain("new run");
    expect(localStorage.getItem(STORAGE_KEY)).toBe("uk");
    expect(document.documentElement.lang).toBe("uk");
  });

  it("TestI18nRoot_OpensInTheStoredLanguage", async () => {
    localStorage.setItem(STORAGE_KEY, "ru");
    const el = await render(
      <I18nRoot>
        <MemoryRouter initialEntries={["/run"]}>
          <SidebarNav tree={visibleNavTree(true, true, undefined)} collapsed={false} />
        </MemoryRouter>
      </I18nRoot>,
    );
    await vi.waitFor(() => expect(el.textContent).toContain("новый запуск"), { timeout: 10_000 });
  });
});

describe("no untranslated text in the shell", () => {
  it("TestLayout_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer(admin);
    const el = await render(
      pseudo(
        <MemoryRouter initialEntries={["/run"]}>
          <Routes>
            <Route path="/" element={<Layout />}>
              <Route path="run" element={<div />} />
            </Route>
          </Routes>
        </MemoryRouter>,
      ),
    );
    expect(el.querySelector(".sidebar-nav")).not.toBeNull();
    // Kept in English: the language names (each in its own language), the
    // product name, the server's version, the pause pill's field key, and the
    // signed-in subject (data).
    expect(
      findUntranslatedText(el, { allow: ["English", "loomcycle", "v1.178.0", "paused_runs_count", "ops"] }),
    ).toEqual([]);
  });

  it("TestSidebarNav_CollapsedPseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(
      pseudo(
        <MemoryRouter initialEntries={["/run"]}>
          <SidebarNav tree={visibleNavTree(true, true, undefined)} collapsed />
        </MemoryRouter>,
      ),
    );
    expect(findUntranslatedText(el)).toEqual([]);
  });

  it("TestAccountMenu_OpenPseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(
      pseudo(
        <MemoryRouter>
          <AccountMenu isAdmin hasTenantScope signedIn />
        </MemoryRouter>,
      ),
    );
    await act(async () => (el.querySelector("button") as HTMLButtonElement).click());
    expect(el.querySelectorAll('[role="menuitem"]').length).toBe(3);
    expect(findUntranslatedText(el)).toEqual([]);
  });

  it("TestBanners_PseudoLocaleLeaveNoEnglish", async () => {
    const el = await render(
      pseudo(
        <MemoryRouter>
          <OpenModeBanner principal={{ ...admin, open_mode: true }} />
          <OAuthReauthNotice items={[{ scope: "user", name: "gmail", reason: "" }]} />
          <ErrorNotice error={new Error("boom")} />
        </MemoryRouter>,
      ),
    );
    expect(el.querySelector(".open-mode-banner")).not.toBeNull();
    // "user" is the credential's scope, a wire value the glossary keeps; "boom"
    // is the error's own message.
    expect(findUntranslatedText(el, { allow: ["boom", "user"] })).toEqual([]);
  });

  it("TestErrorNotice_AclDeniedPseudoLocaleLeavesNoEnglish", async () => {
    const err = new ApiError("403 Forbidden: acl_denied", 403, "acl_denied", {
      action: "read",
      resource: "document",
      reasons: [{ acl: "base", version: 2, rule: 1, effect: "deny" }],
    });
    const el = await render(pseudo(<ErrorNotice error={err} />));
    expect(el.querySelector(".acl-denied")).not.toBeNull();
    expect(findUntranslatedText(el)).toEqual([]);
  });
  it("TestConsoleParts_PseudoLocaleLeavesNoEnglish", async () => {
    const noop = () => {};
    const el = await render(
      pseudo(
        <>
          <CollapseButton label="x-list" onClick={noop} />
          <PaneRail label="x-list" onExpand={noop} />
          <DetailHeader crumbs={[{ label: "x-crumb" }]} />
          <ul>
            <TreeItem depth={0} expandable expanded={false} onToggle={noop} selected={false} onSelect={noop} tabbable name="x-row" />
          </ul>
        </>,
      ),
    );
    // The labels are the calling page's own words (here placeholders).
    expect(findUntranslatedText(el, { allow: ["x-list", "x-crumb", "x-row"] })).toEqual([]);
  });

  it("TestConsoleParts_UkrainianWrapsThePagesLabel", async () => {
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <CollapseButton label="список томів" onClick={() => {}} />
      </LoomcycleI18nProvider>,
    );
    expect(el.querySelector("button")?.getAttribute("aria-label")).toBe("Згорнути список томів");
  });
});
