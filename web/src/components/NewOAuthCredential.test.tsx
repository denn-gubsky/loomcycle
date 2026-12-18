// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { NewOAuthCredential } from "./NewOAuthCredential";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  vi.unstubAllGlobals();
});

const SECRET = "not-a-real-secret";

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function render(onCreated = vi.fn(async () => {})) {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () =>
    root!.render(<NewOAuthCredential userOnly={false} onCancel={() => {}} onCreated={onCreated} onDisabled={() => {}} />),
  );
  return host;
}

function field(el: HTMLElement, label: string): HTMLInputElement | HTMLSelectElement {
  const l = [...el.querySelectorAll("label")].find((x) => x.querySelector("span")?.textContent?.startsWith(label));
  const c = l?.querySelector("input, select");
  if (!c) throw new Error(`no field "${label}"`);
  return c as HTMLInputElement;
}

async function fill(c: HTMLInputElement | HTMLSelectElement, value: string) {
  const proto = c instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(c, value);
  await act(async () => c.dispatchEvent(new Event(c instanceof HTMLSelectElement ? "change" : "input", { bubbles: true })));
}

async function fillStatic(el: HTMLElement) {
  await fill(field(el, "name"), "gdocs");
  await fill(field(el, "resource"), "https://docsmcp.example.com/mcp");
  await fill(field(el, "client"), "static");
  await fill(field(el, "issuer"), "https://accounts.example.com");
  await fill(field(el, "client ID"), "cid-1");
  await fill(field(el, "client secret"), SECRET);
}

async function submit(el: HTMLElement) {
  await act(async () => el.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
  await settle();
}

describe("NewOAuthCredential", () => {
  it("shows the client id and a password secret only for a static client", async () => {
    const el = await render();
    expect(el.querySelector("input[type=password]")).toBeNull();
    await fill(field(el, "client"), "static");
    expect((field(el, "client secret") as HTMLInputElement).type).toBe("password");
    expect(field(el, "client ID")).toBeTruthy();
    await fill(field(el, "token endpoint authentication"), "none");
    expect(el.querySelector("input[type=password]")).toBeNull();
  });

  it("creates a static client and clears the secret", async () => {
    const fetchMock = vi.fn(async (_u: RequestInfo | URL, _i?: RequestInit) => new Response('{"name":"gdocs","scope":"tenant"}', { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    const onCreated = vi.fn(async () => {});
    const el = await render(onCreated);
    await fillStatic(el);
    await act(async () => (el.querySelector(".cred-params > button") as HTMLButtonElement).click());
    await fill(el.querySelector(".cred-param-row input") as HTMLInputElement, "offline");
    await submit(el);
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({
      op: "create",
      usage: "oauth",
      scope: "tenant",
      name: "gdocs",
      oauth: {
        resource: "https://docsmcp.example.com/mcp",
        issuer: "https://accounts.example.com",
        client: { registration: "static", client_id: "cid-1", client_secret: SECRET },
        authorize_params: { access_type: "offline" },
      },
    });
    expect(onCreated).toHaveBeenCalledWith("tenant", "gdocs");
    expect((field(el, "client secret") as HTMLInputElement).value).toBe("");
  });

  it("clears the secret when the server refuses, keeps the rest, and shows why", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response('{"error":"create: oauth.issuer must be an https URL"}', { status: 422 })));
    const el = await render();
    await fillStatic(el);
    await submit(el);
    expect((field(el, "client secret") as HTMLInputElement).value).toBe("");
    expect((field(el, "client ID") as HTMLInputElement).value).toBe("cid-1");
    expect(el.querySelector(".settings-error")?.textContent).toContain("oauth.issuer must be an https URL");
    expect(el.innerHTML).not.toContain(SECRET);
  });
});
