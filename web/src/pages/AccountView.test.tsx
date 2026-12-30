// @vitest-environment happy-dom
import { act, createElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import AccountView, { accountParts } from "./AccountView";

// The account page is mounted for real (effects run) because the sign-in
// methods panel decides what to offer from three fetches: who is signed in,
// which gates the server has, and which identities are linked already.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const passwordGate = { name: "password", kind: "password", label: "Password" };
const ssoGate = { name: "example-sso", kind: "oidc", label: "Sign in with Example SSO" };

interface Opts {
  gates: object[];
  password?: boolean; // a password-gate session (else the account route refuses)
  hasTotp?: boolean;
  passkeys?: number;
  identities?: number;
  linked?: object[]; // the identities themselves, instead of a count
}

function stubServer(o: Opts) {
  const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/v1/_auth/account") {
        if (o.password === false) return json({ code: "not_password_session" }, 403);
        return json({ gate: "password", login: "ada", has_totp: !!o.hasTotp, recovery_codes_left: 7, require_mfa: false });
      }
      if (url === "/v1/_me") return json({ subject: "u-ada", auth: { gate: "password" } });
      if (url === "/ui/login-config.json") return json({ gates: o.gates });
      if (url === "/v1/_users/u-ada/identities")
        return json({
          subject: "u-ada",
          identities: o.linked ?? Array.from({ length: o.identities ?? 0 }, (_, i) => ({ gate: `g${i}`, external_subject: `x${i}` })),
        });
      if (url.startsWith("/v1/_auth/passkeys"))
        return json({
          available: true,
          passkeys: Array.from({ length: o.passkeys ?? 0 }, (_, i) => ({
            id: `pk${i}`,
            name: `key ${i}`,
            created_at: "2026-01-01T00:00:00Z",
            discoverable: true,
            flagged: false,
          })),
        });
      return new Response("{}", { status: 404 });
    }),
  );
}

async function mount(): Promise<{ root: Root; el: HTMLElement }> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () => root.render(createElement(AccountView)));
  // Let every fetch chain settle and re-render.
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
  return { root, el };
}

function names(el: HTMLElement): string[] {
  return [...el.querySelectorAll("[role=tree] .etree-name")].map((n) => n.textContent ?? "");
}

function row(el: HTMLElement, name: string): HTMLElement {
  const n = [...el.querySelectorAll("[role=tree] .etree-name")].find((x) => x.textContent === name);
  if (!n) throw new Error(`no "${name}" row`);
  return n.closest(".etree-row") as HTMLElement;
}

const detail = (el: HTMLElement) => el.querySelector(".console-detail")?.textContent ?? "";

describe("accountParts", () => {
  it("gives a password account all four parts and any other the two needing no password", () => {
    expect(accountParts(true, true)).toEqual(["password", "totp", "passkeys", "methods"]);
    expect(accountParts(false, true)).toEqual(["passkeys", "methods"]);
    expect(accountParts(true, false)).toEqual(["password", "totp", "methods"]);
  });
});

describe("AccountView", () => {
  let mounted: { root: Root; el: HTMLElement } | null = null;
  beforeEach(() => {
    localStorage.clear();
    // happy-dom has no WebAuthn; the page offers passkeys where the browser does.
    vi.stubGlobal("PublicKeyCredential", function PublicKeyCredential() {});
    Object.defineProperty(window.navigator, "credentials", { value: {}, configurable: true });
  });
  afterEach(() => {
    if (mounted) act(() => mounted!.root.unmount());
    mounted?.el.remove();
    mounted = null;
    vi.unstubAllGlobals();
    Reflect.deleteProperty(window.navigator, "credentials");
  });

  it("lists a password account's parts with their state, opening on the password", async () => {
    stubServer({ gates: [passwordGate], hasTotp: false, passkeys: 2, identities: 1 });
    mounted = await mount();
    const el = mounted.el;
    expect(el.textContent).toContain("signed in as ada");
    expect(names(el)).toEqual(["Password", "Authenticator app", "Passkeys", "Sign-in methods"]);
    expect(row(el, "Authenticator app").textContent).toContain("not set up");
    expect(row(el, "Passkeys").textContent).toContain("2");
    expect(row(el, "Sign-in methods").textContent).toContain("1");
    expect(detail(el)).toContain("confirm it is you");
    expect(el.querySelector("[aria-label='Current password']")).not.toBeNull();
    expect(el.querySelector("[aria-label='New password']")).not.toBeNull();
  });

  it("shows the authenticator's state and asks for the code it needs", async () => {
    stubServer({ gates: [passwordGate], hasTotp: true });
    mounted = await mount();
    const el = mounted.el;
    expect(row(el, "Authenticator app").textContent).toContain("set up");
    await act(async () => row(el, "Authenticator app").click());
    expect(detail(el)).toContain("7 left");
    expect(el.querySelector("[aria-label='Authenticator code']")).not.toBeNull();
    expect([...el.querySelectorAll("button")].map((b) => b.textContent)).toContain("Remove authenticator");
  });

  it("offers to link a configured identity-provider gate under the sign-in methods", async () => {
    stubServer({ gates: [passwordGate, ssoGate] });
    mounted = await mount();
    const el = mounted.el;
    await act(async () => row(el, "Sign-in methods").click());
    for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
    const links = [...el.querySelectorAll("button")].filter((b) => b.textContent === "Link Sign in with Example SSO");
    expect(links).toHaveLength(1);
  });

  it("says an account only an operator unlinks is an administrator's, and offers no button for it", async () => {
    stubServer({
      gates: [passwordGate, ssoGate],
      linked: [
        { gate: "example-sso", external_subject: "x1" },
        { gate: "okta", external_subject: "x2", operator_only_unlink: true },
      ],
    });
    mounted = await mount();
    const el = mounted.el;
    await act(async () => row(el, "Sign-in methods").click());
    for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
    const line = (id: string) => [...el.querySelectorAll("tr")].find((tr) => tr.textContent?.includes(id));
    expect(line("x1")?.querySelector("button")?.textContent).toBe("Unlink");
    expect(line("x2")?.querySelector("button")).toBeNull();
    expect(line("x2")?.textContent).toContain("only an administrator can unlink it");
  });

  it("offers no link when no identity-provider gate is configured", async () => {
    stubServer({ gates: [passwordGate] });
    mounted = await mount();
    const el = mounted.el;
    await act(async () => row(el, "Sign-in methods").click());
    for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
    expect(detail(el)).not.toMatch(/\bLink /);
  });

  it("gives a session with no password only its passkeys and sign-in methods", async () => {
    stubServer({ gates: [passwordGate, ssoGate], password: false });
    mounted = await mount();
    const el = mounted.el;
    expect(names(el)).toEqual(["Passkeys", "Sign-in methods"]);
    expect(el.textContent).toContain("no password to manage");
    expect(el.querySelector("[aria-label='Current password']")).toBeNull();
  });
});
