// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";

import { AgentCredentialLends } from "./AgentCredentialLends";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function setInput(el: HTMLInputElement, value: string) {
  const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  setter.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
}

let root: Root | null = null;
afterEach(() => {
  act(() => root?.unmount());
  root = null;
  vi.unstubAllGlobals();
});

describe("AgentCredentialLends", () => {
  it("TestAgentCredentialLends_ListsAPlacementsLendToAndSavesItWithoutAValue", async () => {
    const bodies: Record<string, unknown>[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
        bodies.push(body);
        const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
        if (body.op === "list") {
          return json({ scope: "agent", credentials: [{ name: "forge", scope: "agent", placed_by: "ops", lend_to: ["x/reviewer"] }] });
        }
        return json({ name: "forge", scope: "agent", lend_to: body.lend_to });
      }),
    );
    const el = document.createElement("div");
    document.body.appendChild(el);
    root = createRoot(el);
    act(() => root!.render(<AgentCredentialLends />));

    const agent = el.querySelector("form input") as HTMLInputElement;
    act(() => setInput(agent, "x/orchestrator"));
    act(() => (el.querySelector("form") as HTMLFormElement).dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    await settle();
    expect(bodies[0]).toEqual({ op: "list", scope: "agent", scope_id: "x/orchestrator" });

    const lend = el.querySelector("table input") as HTMLInputElement;
    expect(lend.value).toBe("x/reviewer");
    act(() => setInput(lend, "x/reviewer, x/other"));
    act(() => (el.querySelector("table button") as HTMLButtonElement).click());
    await settle();
    expect(bodies[1]).toEqual({ op: "set_lend_to", scope: "agent", scope_id: "x/orchestrator", name: "forge", lend_to: ["x/reviewer", "x/other"] });
    expect(bodies[1]!.value).toBeUndefined();
  });
});
