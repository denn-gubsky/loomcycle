// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import LoginView from "./LoginView";
import InviteView from "./InviteView";
import ResetView from "./ResetView";

// An app's branding (a config client's logo and accent) on the sign-in,
// invite and reset pages: shown when the server names a branded app, and the
// pages unchanged when it does not.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(node));
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
  return host;
}

const LOGO = "/v1/_oauth/clients/loomboard/logo";
const BRANDED = { label: "Loomboard", logo_url: LOGO, accent: "#1f6feb" };
const json = (body: unknown) => new Response(JSON.stringify(body), { status: 200 });

// stub answers the login config and the link info routes; app is what the
// server says about the app (undefined: nothing). It records each info body.
function stub(app: Record<string, unknown> | undefined) {
  const bodies: Record<string, unknown>[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.startsWith("/ui/login-config.json"))
        return json({
          mode: "strict",
          gates: [{ name: "password", kind: "password", label: "Password" }],
          ...(app ? { app: { destination: "board.example.com", ...app } } : {}),
        });
      if (url === "/v1/_auth/invite/info" || url === "/v1/_auth/reset/info") {
        bodies.push(JSON.parse(String(init?.body ?? "{}")));
        return json({
          gate: "password",
          login: "ada",
          email: "",
          has_totp: false,
          require_mfa: false,
          min_length: 15,
          min_length_with_mfa: 8,
          expires_at: "2026-12-10T00:00:00Z",
          ...(app ? { app } : {}),
        });
      }
      if (url === "/v1/_me") return new Response("{}", { status: 401 });
      return new Response("{}", { status: 404 });
    }),
  );
  return bodies;
}

function card(el: HTMLElement): HTMLElement {
  return el.querySelector(".login-card") as HTMLElement;
}

function expectBranded(el: HTMLElement) {
  const img = el.querySelector("img.login-app-logo");
  expect(img?.getAttribute("src")).toBe(LOGO);
  expect(el.querySelector(".login-app-name")?.textContent).toBe("Loomboard");
  // No SVG is ever inlined: the logo is only an <img>.
  expect(el.querySelector("svg")).toBeNull();
  expect(card(el).classList.contains("login-branded")).toBe(true);
  expect(card(el).style.getPropertyValue("--login-accent")).toBe("#1f6feb");
  expect(card(el).style.getPropertyValue("--login-accent-fg")).toBe("#ffffff");
}

function expectUnbranded(el: HTMLElement) {
  expect(el.querySelector("img")).toBeNull();
  expect(card(el).className).toBe("login-card");
  expect(card(el).getAttribute("style")).toBeNull();
}

const OAUTH = "?oauth=" + encodeURIComponent("client_id=loomboard&redirect_uri=https://board.example.com/cb");

describe("the sign-in page", () => {
  it("TestLoginView_ShowsTheAppsLogoAndAccent", async () => {
    stub(BRANDED);
    window.history.replaceState(null, "", "/ui/login" + OAUTH);
    expectBranded(await render(<LoginView />));
  });

  it("TestLoginView_UnchangedForAnAppWithoutBranding", async () => {
    stub({ label: "Loomboard" });
    window.history.replaceState(null, "", "/ui/login" + OAUTH);
    const el = await render(<LoginView />);
    expectUnbranded(el);
    expect(el.textContent).toContain("Loomboard");
  });

  it("TestLoginView_IgnoresAnAccentThatIsNotAColour", async () => {
    stub({ ...BRANDED, accent: "#1f6feb; background: url(https://evil.example/x)", logo_url: "https://evil.example/x.svg" });
    window.history.replaceState(null, "", "/ui/login" + OAUTH);
    expectUnbranded(await render(<LoginView />));
  });
});

describe.each([
  ["invite", InviteView, "/ui/invite", "#lci_" + "a".repeat(30)],
  ["reset", ResetView, "/ui/reset", "#lcr_" + "a".repeat(30)],
] as const)("the %s page", (_name, Page, path, hash) => {
  it("asks for the link's app and shows its logo and accent", async () => {
    const bodies = stub(BRANDED);
    window.history.replaceState(null, "", path + "?app=loomboard" + hash);
    expectBranded(await render(<Page />));
    expect(bodies[0]).toMatchObject({ app: "loomboard" });
    // The code still left the address bar; the app stays for a reload.
    expect(window.location.hash).toBe("");
  });

  it("is unchanged for a link with no app", async () => {
    const bodies = stub(undefined);
    window.history.replaceState(null, "", path + hash);
    expectUnbranded(await render(<Page />));
    expect(bodies[0]).not.toHaveProperty("app");
  });
});
