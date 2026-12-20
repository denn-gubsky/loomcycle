// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import UsersView from "../pages/UsersView";
import TokenManager from "../components/TokenManager";

// The users page and the operator-token manager in the pseudo-locale (RFC HQ
// P8e): every catalog string comes out accented, so a plain English word left
// on the page is a literal nobody extracted.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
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

async function click(el: Element | null | undefined) {
  expect(el).toBeTruthy();
  await act(async () => (el as HTMLElement).click());
  await settle();
}

const pseudo = (node: ReactNode) => (
  <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
    {node}
  </LoomcycleI18nProvider>
);

// UsersView reads the admin's tenant focus from the Layout's outlet context.
const inLayout = (node: ReactNode) => (
  <MemoryRouter initialEntries={["/users"]}>
    <Routes>
      <Route element={<Outlet context={{ focusTenant: "" }} />}>
        <Route path="users" element={node} />
      </Route>
    </Routes>
  </MemoryRouter>
);

const at = "2026-11-09T10:00:00Z";

function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url.startsWith("/v1/_users/") && url.endsWith("/tokens"))
        return json({
          subject: "alice",
          tokens: [
            { def_id: "otd_1", name: "alice-1", scopes: ["runs:create"], created_at: at, active: true },
            { def_id: "otd_2", name: "alice-2", scopes: ["runs:create"], created_at: at, expires_at: at, active: false },
          ],
        });
      if (url.startsWith("/v1/_users/guests"))
        return json({
          guests: [
            { tenant_id: "acme", subject: "guest:engineers:gil", home_tenant: "engineers", home_subject: "gil", access_mode: "tenant", groups: ["deployers"], expires_at: at, note: "ticket-7", created_at: at, created_by: "root", live: true },
            { tenant_id: "acme", subject: "guest:engineers:hana", home_tenant: "engineers", home_subject: "hana", access_mode: "tenant", groups: [], note: "", created_at: at, created_by: "root", live: false },
          ],
        });
      if (url.startsWith("/v1/_users"))
        return json({
          users: [
            { user_id: "guest:engineers:gil", registered: true, status: "active", access_mode: "tenant", running_count: 0, total_count: 1, last_started_at: at },
            { user_id: "guest:engineers:hana", registered: true, status: "active", access_mode: "tenant", running_count: 0, total_count: 1, last_started_at: at },
            { user_id: "alice", registered: true, status: "pending", access_mode: "tenant", running_count: 0, total_count: 1, last_started_at: at },
            { user_id: "bob", registered: true, display_name: "Bob Builder", status: "active", access_mode: "isolated", running_count: 2, total_count: 27927, last_started_at: at },
            { user_id: "carol", registered: true, status: "active", access_mode: "tenant", running_count: 0, total_count: 3, last_started_at: at, erased_at: at },
            { user_id: "dave", registered: false, running_count: 0, total_count: 4, last_started_at: at },
          ],
        });
      // The groups and bindings the access cell reads: an error, so the page
      // shows its own "unavailable" line (the cell itself is the acl part's).
      if (url.startsWith("/v1/_groups") || url.startsWith("/v1/_aclbinding")) return new Response("boom", { status: 500 });
      if (url === "/v1/_operatortokendef/names")
        return json({
          names: [
            { name: "ci", tenant_id: "acme", subject: "tok-ci", token_count: 2, has_current: true, current_def_id: "otd_9", last_updated: at },
            { name: "old", tenant_id: "acme", subject: "tok-old", token_count: 1, has_current: false, last_updated: at },
            { name: "scrape", tenant_id: "", subject: "tok-scrape", token_count: 1, has_current: true, current_def_id: "otd_8", last_updated: at },
          ],
        });
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

// Kept in English on these pages: the console's shared parts (the collapse and
// show-the-list buttons, a tree row's expand/collapse caret, the breadcrumb
// label) belong to the console component, not to this area; the dates are the
// formatter's (the pseudo-locale formats as English); the rest is data —
// subjects, display names, token names, tenant ids, def ids, scopes — and the
// server's own error text.
const SHARED = [/Collapse the /, /Show the /, "Breadcrumb", "collapse", "expand"];
const DATE = /[A-Z][a-z]{2} \d{1,2}, \d{4}, \d{1,2}:\d{2} [AP]M/;
const DATA = [DATE, "guest:engineers:gil", "guest:engineers:hana", "engineers", "alice", "Bob Builder", "bob", "carol", "dave", "def_id", "runs:create", "boom", "Internal Server Error"];

describe("no untranslated text in the users page", () => {
  it("TestUsersView_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(pseudo(inLayout(<UsersView />)));
    // The first pending user opens with its record, access line and tokens.
    expect(el.querySelector(".users-tokens-table")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: [...SHARED, ...DATA] })).toEqual([]);

    // An unregistered subject, an erased one, a section, and the new-user form.
    const item = (name: string) =>
      [...el.querySelectorAll(".etree-row")].find((r) => r.textContent?.includes(name));
    await click(item("dave"));
    expect(findUntranslatedText(el, { allow: [...SHARED, ...DATA] })).toEqual([]);
    await click(item("carol"));
    expect(findUntranslatedText(el, { allow: [...SHARED, ...DATA] })).toEqual([]);
    await click(el.querySelector(".onto-section .etree-row"));
    expect(findUntranslatedText(el, { allow: [...SHARED, ...DATA] })).toEqual([]);
    await click(el.querySelector(".console-toolbar .console-primary"));
    expect(el.querySelector(".users-form")).not.toBeNull();
    // The access-mode options are the wire values `tenant` / `isolated`.
    expect(findUntranslatedText(el, { allow: [...SHARED, ...DATA, "tenant", "isolated"] })).toEqual([]);
  });

  it("TestUsersView_GuestsPseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(pseudo(inLayout(<UsersView />)));
    const allow = [...SHARED, ...DATA, "gil", "hana", "deployers", "ticket-7", "root", "tenant", "isolated"];
    const item = (name: string) =>
      [...el.querySelectorAll(".etree-row")].find((r) => r.textContent?.includes(name));
    await click(item("guest:engineers:hana"));
    expect(findUntranslatedText(el, { allow })).toEqual([]);
    await click(item("guest:engineers:gil"));
    expect(findUntranslatedText(el, { allow })).toEqual([]);
    // The membership form, then the admission form.
    await click(el.querySelectorAll(".console-detail-actions button")[1]);
    expect(el.querySelector(".users-form input[type=checkbox]")).not.toBeNull();
    expect(findUntranslatedText(el, { allow })).toEqual([]);
    await click(el.querySelectorAll(".console-toolbar-actions button")[2]);
    expect(el.querySelectorAll(".users-form input[type=text]").length).toBe(3);
    expect(findUntranslatedText(el, { allow })).toEqual([]);
  });

  it("TestUsersView_EditFormPseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(pseudo(inLayout(<UsersView />)));
    const edit = [...el.querySelectorAll(".console-detail-header button")].find(
      (b) => !b.closest("nav") && !b.className.includes("console-primary") && !b.className.includes("danger"),
    );
    await click(edit);
    expect(el.querySelector(".users-form select")).not.toBeNull();
    // The access-mode options are the wire values `tenant` / `isolated`.
    expect(findUntranslatedText(el, { allow: [...SHARED, ...DATA, "tenant", "isolated"] })).toEqual([]);
  });

  it("TestUsersView_UkrainianBundleTranslatesThePage", async () => {
    stubServer();
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        {inLayout(<UsersView />)}
      </LoomcycleI18nProvider>,
    );
    expect(el.querySelector("h2")?.textContent).toBe("Користувачі");
    expect(el.textContent).toContain("Випустити токен");
  });
});

describe("no untranslated text in the token manager", () => {
  it("TestTokenManager_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(pseudo(<MemoryRouter><TokenManager /></MemoryRouter>));
    expect(el.querySelector(".console-meta-grid")).not.toBeNull();
    // Longest first: an allowed name is cut out of the text before a shorter one.
    const allow = [...SHARED, DATE, "tok-scrape", "tok-ci", "tok-old", "scrape", "acme", "ci", "old", "otd_9", "otd_8"];
    expect(findUntranslatedText(el, { allow })).toEqual([]);

    // A tenant's summary, a retired token, and the mint form.
    await click(el.querySelector(".onto-section .etree-row"));
    expect(findUntranslatedText(el, { allow })).toEqual([]);
    const old = [...el.querySelectorAll(".etree-row")].find((r) => r.textContent?.includes("old"));
    await click(old);
    expect(findUntranslatedText(el, { allow })).toEqual([]);
    await click(el.querySelector(".console-toolbar .console-primary"));
    expect(el.querySelector(".token-form")).not.toBeNull();
    // The form's examples are identifiers, as is the worker scope's checkbox list.
    expect(findUntranslatedText(el, { allow: [...allow, "jobember-prod", "jobember", "tok-<name>"] })).toEqual([]);
  });
});
