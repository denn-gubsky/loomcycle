// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, PSEUDO_LOCALE, pseudoBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import LoginView, { OtpStepFields } from "../pages/LoginView";
import InviteView from "../pages/InviteView";
import ResetView from "../pages/ResetView";
import PendingView from "../pages/PendingView";
import LogoutView from "../pages/LogoutView";
import DeviceView from "../pages/DeviceView";
import AccountView from "../pages/AccountView";
import { RecoveryCodes, ResetPasskeys } from "../components/PasswordGateParts";

// The access area's sign-in pages and account page (RFC HQ P8e) in the
// pseudo-locale: every catalog string comes out accented, so a plain English
// word left on the page is a literal nobody extracted.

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
  window.history.replaceState(null, "", "/");
  delete (window as { PublicKeyCredential?: unknown }).PublicKeyCredential;
  delete (navigator as { credentials?: unknown }).credentials;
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

const pseudo = (node: ReactNode) => (
  <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
    <MemoryRouter>{node}</MemoryRouter>
  </LoomcycleI18nProvider>
);

// A date as the formatter writes it in the pseudo-locale (English month names).
const DATE = /[A-Z][a-z]{2} \d{1,2}, \d{4}(, \d{1,2}:\d{2}\s[AP]M)?/;

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const totp = { secret: "JBSWY3DPEHPK3PXP", otpauth_uri: "otpauth://totp/x", enrolment: "e1" };

// One server for every page here: each answers only its own routes.
function stubServer(opts: { me?: number } = {}) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith("/ui/login-config.json"))
        return json({
          mode: "strict",
          app: { label: "Loomboard", destination: "board.example.test" },
          gates: [
            { name: "token", kind: "token", label: "Access token" },
            { name: "password", kind: "password", label: "Password sign-in" },
            { name: "sso", kind: "oidc", label: "Example SSO" },
            { name: "proxy", kind: "header", label: "Example Proxy" },
            { name: "passkey", kind: "passkey", label: "passkey" },
          ],
        });
      if (url === "/v1/_me")
        return opts.me === 401
          ? json({}, 401)
          : json({ subject: "u-ada", auth: { gate: "password", status: "pending" } });
      if (url === "/v1/_auth/invite/info")
        return json({
          gate: "password",
          login: "",
          email: "ada@example.test",
          has_totp: true,
          has_passkey: true,
          require_mfa: false,
          min_length: 15,
          min_length_with_mfa: 8,
          expires_at: "2026-12-10T00:00:00Z",
          totp,
        });
      if (url === "/v1/_auth/reset/info")
        return json({
          gate: "password",
          login: "ada",
          has_totp: true,
          has_passkey: true,
          require_mfa: false,
          min_length: 15,
          min_length_with_mfa: 8,
          expires_at: "2026-12-10T00:00:00Z",
        });
      if (url === "/v1/_auth/device/info")
        return json({
          client_id: "loomcycle-cli",
          scopes: [],
          source_addr: "",
          created_at: "2026-12-04T10:00:00Z",
          expires_at: "2026-12-04T10:10:00Z",
          tenant_id: "acme",
          subject: "u-ada",
        });
      if (url === "/v1/_auth/account")
        return json({ gate: "password", login: "ada", has_totp: true, recovery_codes_left: 7, require_mfa: false });
      if (url === "/v1/_users/u-ada/identities")
        return json({ subject: "u-ada", identities: [{ gate: "sso", external_subject: "x1", email: "ada@example.test" }] });
      if (url.startsWith("/v1/_auth/passkeys"))
        return json({
          available: true,
          passkeys: [
            {
              id: "pk1",
              name: "laptop",
              created_at: "2026-01-01T00:00:00Z",
              last_used_at: "2026-02-01T00:00:00Z",
              discoverable: true,
              flagged: true,
            },
          ],
        });
      return new Response("{}", { status: 404 });
    }),
  );
}

// Data and identifiers the pages show as they are: the product name, gate
// labels and logins from the server, a device's client id. Longest first: an
// allowed string is cut out of the text before the next is looked for.
const DATA = ["loomcycle-cli", "loomcycle", "Loomboard", "board.example.test", "Example SSO", "Example Proxy", "ada@example.test", "u-ada", "ada"];

describe("the sign-in pages leave no English in the pseudo-locale", () => {
  it("TestLoginView_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    window.history.replaceState(null, "", "/ui/login?error=login_expired");
    const el = await render(pseudo(<LoginView />));
    expect(el.querySelector("form")).not.toBeNull();
    // "Access token", "Password sign-in", "passkey" are the gates' labels (data).
    expect(findUntranslatedText(el, { allow: [...DATA, "Access token", "Password sign-in", "passkey"] })).toEqual([]);
  });

  it("TestOtpStep_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(pseudo(<OtpStepFields login="ada" otp="" onOtp={() => {}} onRestart={() => {}} disabled={false} />));
    expect(findUntranslatedText(el, { allow: ["ada"] })).toEqual([]);
  });

  it("TestInviteView_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    window.history.replaceState(null, "", "/ui/invite#lci_" + "a".repeat(30));
    const el = await render(pseudo(<InviteView />));
    expect(el.querySelector("input[type=checkbox]")).not.toBeNull();
    // The login field's value is the invited e-mail.
    expect(findUntranslatedText(el, { allow: DATA })).toEqual([]);
  });

  it("TestResetView_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    window.history.replaceState(null, "", "/ui/reset#lcr_" + "a".repeat(30));
    const el = await render(pseudo(<ResetView />));
    expect(el.querySelector("strong")?.textContent).toBe("ada");
    expect(findUntranslatedText(el, { allow: DATA })).toEqual([]);
  });

  it("TestPasswordGateParts_PseudoLocaleLeavesNoEnglish", async () => {
    const at = "2026-11-09T10:00:00Z";
    const el = await render(
      pseudo(
        <>
          <RecoveryCodes codes={["abcd-efgh"]} onDone={() => {}} />
          <ResetPasskeys
            passkeys={[{ name: "", created_at: at, used_for_reset: true }]}
            removed={[{ name: "intruder", created_at: at }]}
            onDone={() => {}}
          />
        </>,
      ),
    );
    // "intruder" is a passkey's name (data); the date is the formatter's, which
    // writes the pseudo-locale's dates in English.
    expect(findUntranslatedText(el, { allow: ["intruder", DATE] })).toEqual([]);
  });

  it("TestPendingView_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    const el = await render(pseudo(<PendingView />));
    expect(el.querySelector("code")?.textContent).toBe("u-ada");
    expect(findUntranslatedText(el, { allow: DATA })).toEqual([]);
  });

  it("TestLogoutView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(pseudo(<LogoutView />));
    expect(findUntranslatedText(el, { allow: DATA })).toEqual([]);
  });

  it("TestDeviceView_PseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    window.history.replaceState(null, "", "/ui/device#BCDF-GHJK");
    const el = await render(pseudo(<DeviceView />));
    // The code form first ("BCDF-GHJK" is the placeholder's example code).
    expect(findUntranslatedText(el, { allow: [...DATA, "BCDF-GHJK"] })).toEqual([]);
    await act(async () => el.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    await settle();
    expect(el.querySelector("dl")).not.toBeNull();
    // The client id, the subject and the tenant are the request's own (data).
    expect(findUntranslatedText(el, { allow: [...DATA, "acme", DATE] })).toEqual([]);
  });

  it("TestDeviceView_SignedOutPseudoLocaleLeavesNoEnglish", async () => {
    stubServer({ me: 401 });
    const el = await render(pseudo(<DeviceView />));
    expect(el.querySelector("a.login-btn")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: DATA })).toEqual([]);
  });
});

describe("the account page leaves no English in the pseudo-locale", () => {
  // The console's own pieces (console/parts.tsx, another area's): the pane's
  // collapse and show buttons, a tree row's expander and the breadcrumb's label.
  const SHARED = ["Collapse the", "Show the", "expand", "Breadcrumb"];

  const pick = async (el: HTMLElement, index: number) => {
    const rows = el.querySelectorAll<HTMLElement>("[role=tree] .etree-row");
    await act(async () => rows[index].click());
    await settle();
  };

  it("TestAccountView_EveryPartPseudoLocaleLeavesNoEnglish", async () => {
    stubServer();
    // A browser that can make passkeys, so the passkeys part shows.
    (window as { PublicKeyCredential?: unknown }).PublicKeyCredential = function () {};
    Object.defineProperty(navigator, "credentials", { value: {}, configurable: true });
    const el = await render(pseudo(<AccountView />));
    expect(el.querySelectorAll("[role=tree] .etree-row").length).toBe(4);
    for (let i = 0; i < 4; i++) {
      await pick(el, i);
      // "laptop" is the passkey's name and "Example SSO" the linked gate's label.
      expect(findUntranslatedText(el, { allow: [...DATA, ...SHARED, "laptop", DATE] }), `part ${i}`).toEqual([]);
    }
  });
});

describe("the access area in Ukrainian", () => {
  it("TestLoginView_UkrainianBundleTranslatesThePage", async () => {
    stubServer();
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <LoginView />
      </LoomcycleI18nProvider>,
    );
    expect(el.querySelector("h1")?.textContent).toBe("Вхід");
    expect(el.textContent).toContain("Забули пароль?");
  });
});
