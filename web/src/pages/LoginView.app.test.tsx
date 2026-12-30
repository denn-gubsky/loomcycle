// @vitest-environment happy-dom
import { act, createElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import LoginView from "./LoginView";

// An app sign-in (/ui/login?oauth=…) whose app names the gates it accepts:
// the page offers what the server lists, and does not continue with a
// session from a gate the app does not accept.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const oauth = "response_type=code&client_id=board&redirect_uri=https%3A%2F%2Fboard.example%2Fcb&state=s";
const entra = { name: "entra", kind: "oidc", label: "Sign in with Entra" };

function stubServer(app: object, gates: object[], sessionGate: string | null) {
  const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith("/ui/login-config.json")) return json({ mode: "strict", gates, login_origins: [], app });
      if (url === "/v1/_me") {
        return sessionGate === null ? json({ code: "unauthorized" }, 401) : json({ subject: "u", auth: { gate: sessionGate } });
      }
      return new Response("{}", { status: 404 });
    }),
  );
}

let root: Root | null = null;

async function mount(query: Record<string, string> = { oauth }): Promise<HTMLElement> {
  window.history.replaceState(null, "", "/ui/login?" + new URLSearchParams(query).toString());
  try {
    window.sessionStorage.clear();
  } catch {
    /* no storage */
  }
  const el = document.createElement("div");
  document.body.appendChild(el);
  root = createRoot(el);
  await act(async () => root!.render(createElement(LoginView)));
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
  return el;
}

afterEach(() => {
  act(() => root?.unmount());
  root = null;
  document.body.innerHTML = "";
  vi.unstubAllGlobals();
});

describe("LoginView for an app that names its gates", () => {
  it("stays on the page, offering the app's gates, with a session from another gate", async () => {
    stubServer({ label: "Board", destination: "board.example", allowed_gates: ["entra"] }, [entra], "paste");
    const el = await mount();
    expect(window.location.pathname).toBe("/ui/login");
    expect(el.textContent).toContain("Board needs a different sign-in");
    const buttons = [...el.querySelectorAll(".login-btn")].map((b) => b.textContent);
    expect(buttons).toEqual(["Sign in with Entra"]);
  });

  it("continues to the app with a session from a gate it accepts", async () => {
    stubServer({ label: "Board", destination: "board.example", allowed_gates: ["entra"] }, [entra], "entra");
    const el = await mount();
    expect(window.location.pathname).toBe("/v1/_oauth/authorize");
    expect(el.textContent).not.toContain("needs a different sign-in");
  });

  it("continues with any session when the app names no gates", async () => {
    stubServer({ label: "Board", destination: "board.example" }, [entra], "paste");
    await mount();
    expect(window.location.pathname).toBe("/v1/_oauth/authorize");
  });

  it("waits for a new sign-in when the app asks for one, whatever session the browser has", async () => {
    stubServer({ label: "Board", destination: "board.example", sign_in_again: true }, [entra], "entra");
    const el = await mount();
    expect(window.location.pathname).toBe("/ui/login");
    expect(el.textContent).toContain("Board asks you to sign in again");
  });
});

describe("LoginView after a refusal", () => {
  const href = (el: HTMLElement) => new URL(el.querySelector("a.login-btn")!.getAttribute("href")!, "https://lc.example");

  it("asks the provider for another account and keeps the app", async () => {
    stubServer({ label: "Board", destination: "board.example" }, [entra], null);
    const el = await mount({ oauth, error: "login_failed", gate: "entra" });
    expect(el.textContent).toContain("You can try again with another account.");
    expect(href(el).searchParams.get("another_account")).toBe("1");
    expect(href(el).searchParams.get("return_to")).toBe("/ui/login?" + new URLSearchParams({ oauth }).toString());
  });

  it("does not on a first visit", async () => {
    stubServer({ label: "Board", destination: "board.example" }, [entra], null);
    expect(href(await mount()).searchParams.has("another_account")).toBe(false);
  });
});
