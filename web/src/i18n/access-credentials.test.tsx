// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import { OAUTH_AUTHORIZE_PARAM_KEYS, type CredentialMeta, type OAuthConnectStart } from "../api";
import type { ConnectDeps } from "../lib/oauthConnect";
import { OAUTH_TOKEN_AUTHS } from "../lib/oauthCreate";
import { CRYPTO_KEY_ENCODINGS, CRYPTO_KEY_TYPES } from "../lib/cryptoKeys";
import { CredentialsPanel } from "../components/CredentialsPanel";
import { OAuthConnect } from "../components/OAuthConnect";

// The credentials pages (RFC HQ P8e) in the pseudo-locale: every catalog string
// comes out accented, so a plain English word left on the page is a literal
// nobody extracted.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
beforeEach(() => vi.stubGlobal("confirm", () => false));
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
  localStorage.clear();
});

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(<MemoryRouter>{node}</MemoryRouter>));
  await settle();
  return host;
}

const pseudo = (node: ReactNode) => (
  <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
    {node}
  </LoomcycleI18nProvider>
);

const at = "2026-11-09T10:00:00Z";
const tenantCreds: CredentialMeta[] = [
  {
    name: "ANTHROPIC_API_KEY",
    scope: "tenant",
    created_at: at,
    updated_at: at,
    expires_at: "2027-01-01T00:00:00Z",
    expired: false,
    allowed_urls: [],
    username: "bot",
  },
];
const userCreds: CredentialMeta[] = [
  {
    name: "invoice-signing",
    scope: "user",
    usage: "crypto",
    key_type: "ed25519",
    current_version: 4,
    min_version: 2,
    expires_at: "2027-01-01T00:00:00Z",
    expired: false,
    versions: [
      { version: 1, retired: true },
      { version: 2 },
      { version: 3 },
      { version: 4 },
    ] as CredentialMeta["versions"],
    created_at: at,
  },
  {
    name: "docs",
    scope: "user",
    usage: "oauth",
    oauth: { resource: "https://docs.example.com/mcp", state: "connected", connected_as: "ada@example.com" },
  },
];

function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url === "/v1/_credentialdef") {
        const body = JSON.parse(String(init?.body ?? "{}")) as { op: string; scope: string };
        if (body.op === "list") return json({ credentials: body.scope === "tenant" ? tenantCreds : userCreds });
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

async function click(el: Element | null | undefined) {
  if (!el) throw new Error("nothing to click");
  await act(async () => (el as HTMLElement).click());
  await settle();
}

async function choose(el: Element, value: string) {
  (el as HTMLSelectElement).value = value;
  await act(async () => el.dispatchEvent(new Event("change", { bubbles: true })));
  await settle();
}

const row = (el: HTMLElement, name: string) =>
  [...el.querySelectorAll(".etree-row")].find((r) => r.querySelector(".etree-name")?.textContent === name);

// Kept in English, each for a reason: the credentials' names, key type, scope
// values, URLs and account (data and wire values); "OAuth" (a protocol name the
// glossary keeps); and the shared console parts' own labels ("collapse",
// "expand", "Breadcrumb", "Collapse the …"), which belong to another area's PR;
// the key types and encodings in the selects (wire values); and the dates, which come from useFormat (the pseudo-locale formats them as
// English does).
const ALLOW = [
  ...OAUTH_AUTHORIZE_PARAM_KEYS,
  ...OAUTH_TOKEN_AUTHS,
  "access_type = offline, prompt = consent",
  // The default flow named in its option, "default (code)".
  /\((code|device)\)/,
  ...CRYPTO_KEY_TYPES,
  ...CRYPTO_KEY_ENCODINGS,
  /[A-Z][a-z]{2} \d{1,2}, \d{4}, \d{1,2}:\d{2}\s[AP]M/,
  "ANTHROPIC_API_KEY",
  "invoice-signing",
  "ed25519",
  /https:\/\/docs\.example\.com\/mcp/,
  "ada@example.com",
  "docs",
  "bot",
  "tenant",
  "user",
  "OAuth",
  "Collapse the",
  "Breadcrumb",
  "collapse",
  "expand",
];

describe("the credentials pages leave no English in the pseudo-locale", () => {
  it("TestCredentialsPanel_EveryPanePseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(pseudo(<CredentialsPanel />));
    // The first secret opens on its own.
    expect(el.querySelector(".console-meta-grid")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);

    await click(row(el, "invoice-signing"));
    expect(el.querySelector(".cred-versions")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);

    await click(row(el, "docs"));
    expect(el.querySelector(".oauth-connect")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);

    // A section: its help text.
    await click(el.querySelector(".onto-section > .etree-row"));
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);

    // The + New menu and both forms.
    await click(el.querySelector('[aria-haspopup="menu"]'));
    expect(el.querySelectorAll('[role="menuitem"]').length).toBe(3);
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(el.querySelectorAll('[role="menuitem"]')[0]);
    expect(el.querySelector(".cred-form")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(el.querySelector('[aria-haspopup="menu"]'));
    await click(el.querySelectorAll('[role="menuitem"]')[1]);
    // The OAuth form, with a static client and one authorization parameter.
    await choose(el.querySelectorAll(".cred-form select")[0], "static");
    await click(el.querySelector(".cred-params > button"));
    expect(el.querySelector(".cred-param-row")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(el.querySelector('[aria-haspopup="menu"]'));
    await click(el.querySelectorAll('[role="menuitem"]')[2]);
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // The import half of the crypto-key form.
    const importBtn = [...el.querySelectorAll(".cred-form button")].find((b) => b.getAttribute("type") === "button");
    await click(importBtn);
    expect(el.querySelector('.cred-form input[type="password"]')).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestCredentialsPanel_MinePseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(pseudo(<CredentialsPanel userOnly />));
    await click(el.querySelector(".onto-section > .etree-row"));
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestOAuthConnect_ConnectPhasesPseudoLocaleLeaveNoEnglish", async () => {
    const start: OAuthConnectStart = {
      name: "docs",
      scope: "user",
      status: "pending_connect",
      user_code: "ABCD-EFGH",
      verification_uri: "https://auth.example.com/device",
      verification_uri_complete: "https://auth.example.com/device?user_code=ABCD-EFGH",
      expires_in: 300,
      interval: 5,
    };
    const deps: ConnectDeps = {
      start: async () => start,
      status: async () => ({ name: "docs", scope: "user", usage: "oauth", oauth: { resource: "", state: "pending_connect" } }),
      sleep: () => new Promise(() => {}),
      now: () => 0,
    };
    const meta: CredentialMeta = {
      name: "docs",
      scope: "user",
      usage: "oauth",
      oauth: { resource: "https://docs.example.com/mcp", state: "needs_reauth", last_error: "grant lost" },
    };
    const el = await render(pseudo(<OAuthConnect meta={meta} scope="user" onChanged={() => {}} deps={deps} />));
    // "grant lost" is the server's own error text.
    expect(findUntranslatedText(el, { allow: [...ALLOW, "grant lost"] })).toEqual([]);
    await click(el.querySelector("button"));
    expect(el.querySelector(".oauth-code")).not.toBeNull();
    // The code and the verification link are data.
    expect(findUntranslatedText(el, { allow: [...ALLOW, "ABCD-EFGH"] })).toEqual([]);
  });

  it("TestOAuthConnect_SignInPhasePseudoLocaleLeavesNoEnglish", async () => {
    vi.stubGlobal("open", () => null);
    const deps: ConnectDeps = {
      start: async () => ({
        name: "docs", scope: "user", status: "pending_connect", flow: "code",
        authorization_url: "https://accounts.example.com/authorize", expires_in: 600,
      }),
      status: async () => ({ name: "docs", scope: "user", usage: "oauth", oauth: { resource: "", state: "pending_connect" } }),
      sleep: () => new Promise(() => {}),
      now: () => 0,
    };
    const meta: CredentialMeta = {
      name: "docs",
      scope: "user",
      usage: "oauth",
      oauth: {
        resource: "https://docs.example.com/mcp", state: "pending_connect", registration: "static",
        client_id: "cid-1", redirect_uri: "https://loom.example.com/v1/_oauth/credential/callback",
      },
    };
    const el = await render(pseudo(<OAuthConnect meta={meta} scope="user" onChanged={() => {}} deps={deps} />));
    await click(el.querySelector(".oauth-connect-actions button"));
    expect(el.querySelector(".oauth-code a")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: [...ALLOW, "cid-1", meta.oauth!.redirect_uri!] })).toEqual([]);
  });
});

describe("the credentials pages in Ukrainian", () => {
  it("TestCredentialsPanel_UkrainianBundleShowsUkrainian", async () => {
    stubServer();
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <CredentialsPanel userOnly />
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toContain("Мої облікові дані");
    expect(el.textContent).toContain("Облікових даних: 2");
  });
});
