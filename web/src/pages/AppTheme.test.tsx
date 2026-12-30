// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import LoginView from "./LoginView";
import InviteView from "./InviteView";
import ResetView from "./ResetView";

// The theme and the colours an app gives loomcycle's sign-in, invite and reset
// pages (RFC JJ), and the line that always says whose page it is.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
function unmount() {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
}
afterEach(() => {
  unmount();
  vi.unstubAllGlobals();
  localStorage.clear();
  window.history.replaceState(null, "", "/");
  document.documentElement.removeAttribute("data-theme");
});

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(node));
  await settle();
  return host;
}
async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

const DARK = {
  accent: "#4c60d8",
  accent_text: "#ffffff",
  background: "#0e1120",
  surface: "#181c2f",
  text: "#e4e7f0",
  muted: "#9da0ac",
  border: "#3d4152",
  link: "#6d7edd",
};
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

function stub(app: Record<string, unknown> | undefined) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith("/ui/login-config.json"))
        return json({
          mode: "strict",
          gates: [{ name: "password", kind: "password", label: "Password" }],
          ...(app ? { app: { destination: "app.acme.example", ...app } } : {}),
        });
      if (url.endsWith("/info"))
        return json({ gate: "password", login: "ada", email: "", has_totp: false, require_mfa: false, min_length: 15,
          min_length_with_mfa: 8, expires_at: "2026-12-31T00:00:00Z", ...(app ? { app } : {}) });
      if (url === "/v1/_auth/complete/password") return json({ code: "otp_required" }, 401);
      return json({}, url === "/v1/_me" ? 401 : 404);
    }),
  );
}

const theme = () => document.documentElement.getAttribute("data-theme");
const page = (el: HTMLElement) => el.querySelector(".login-page") as HTMLElement;
const THROUGH = "Signing in to Acme through loomcycle";
const loginAt = (t: string) =>
  "/ui/login?" + new URLSearchParams({ oauth: "client_id=acme-app&redirect_uri=x" + (t ? "&ui_theme=" + t : "") });

const PAGES = [
  ["sign-in", LoginView, (t: string) => loginAt(t)],
  ["refused sign-in", LoginView, (t: string) => loginAt(t) + "&error=login_failed&gate=idp"],
  ["invite", InviteView, (t: string) => `/ui/invite?app=acme-app&ui_theme=${t}#lci_` + "a".repeat(30)],
  ["reset", ResetView, (t: string) => `/ui/reset?app=acme-app&ui_theme=${t}#lcr_` + "a".repeat(30)],
] as const;

describe.each(PAGES)("the %s page", (_name, Page, at) => {
  it("takes the app's theme and never stores it", async () => {
    localStorage.setItem("loomcycle.theme", "light");
    const set = vi.spyOn(Storage.prototype, "setItem");
    stub({ label: "Acme", ui_theme: "dark" });
    window.history.replaceState(null, "", at("dark"));
    await render(<Page />);
    expect(theme()).toBe("dark");
    expect(localStorage.getItem("loomcycle.theme")).toBe("light");
    expect(set.mock.calls.filter(([k]) => k === "loomcycle.theme")).toEqual([]);
    set.mockRestore();
    // Leaving for a page of the console gives the person's own theme back.
    unmount();
    expect(theme()).toBe("light");
  });

  it("goes back to the person's theme when the server knows no such app", async () => {
    localStorage.setItem("loomcycle.theme", "light");
    document.documentElement.setAttribute("data-theme", "dark"); // as the inline script painted it
    stub(undefined);
    window.history.replaceState(null, "", at("dark"));
    const el = await render(<Page />);
    expect(theme()).toBe("light");
    expect(el.textContent).not.toContain("through loomcycle");
  });

  it("sets the app's colours only as custom properties, per theme", async () => {
    stub({ label: "Acme", ui_theme: "dark", colors: { dark: DARK } });
    window.history.replaceState(null, "", at("dark"));
    const p = page(await render(<Page />));
    expect(p.classList.contains("login-own-dark")).toBe(true);
    expect(p.classList.contains("login-own-light")).toBe(false);
    expect(p.style.getPropertyValue("--login-dark-background")).toBe("#0e1120");
    expect(p.style.getPropertyValue("--login-dark-accent-text")).toBe("#ffffff");
    expect(Array.from(p.style).every((k) => k.startsWith("--login-dark-"))).toBe(true);
    expect(Array.from(p.style)).toHaveLength(8);
  });

  it("drops a set of colours with a value that is not #rrggbb", async () => {
    stub({ label: "Acme", colors: { dark: { ...DARK, surface: "#181c2f; background: url(https://evil.example/x)" } } });
    window.history.replaceState(null, "", at(""));
    const p = page(await render(<Page />));
    expect(p.className).toBe("login-page");
    expect(p.getAttribute("style")).toBeNull();
  });

  it("says the person signs in through loomcycle", async () => {
    stub({ label: "Acme", colors: { dark: DARK } });
    window.history.replaceState(null, "", at("dark"));
    expect((await render(<Page />)).querySelector(".login-through")?.textContent).toBe(THROUGH);
  });
});

it("keeps the line, the theme and the colours on the second-factor step", async () => {
  stub({ label: "Acme", ui_theme: "dark", colors: { dark: DARK } });
  window.history.replaceState(null, "", loginAt("dark"));
  const el = await render(<LoginView />);
  const type = (name: string, v: string) => {
    const i = el.querySelector(`input[name="${name}"]`) as HTMLInputElement;
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(i, v);
    i.dispatchEvent(new Event("input", { bubbles: true }));
  };
  await act(async () => {
    type("username", "ada");
    type("password", "correct horse battery");
  });
  await act(async () => (el.querySelector("button[type=submit]") as HTMLButtonElement).click());
  await settle();
  expect(el.querySelector('input[name="one-time-code"]')).not.toBeNull();
  expect(el.querySelector(".login-through")?.textContent).toBe(THROUGH);
  expect(theme()).toBe("dark");
  expect(page(el).classList.contains("login-own-dark")).toBe(true);
});
