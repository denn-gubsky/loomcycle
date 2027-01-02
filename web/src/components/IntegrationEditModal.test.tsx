// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import IntegrationEditModal, { type IntegrationKind } from "./IntegrationEditModal";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root;
let el: HTMLElement;
let sent: Record<string, unknown> | undefined;

beforeEach(() => {
  sent = undefined;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_url: RequestInfo | URL, init?: RequestInit) => {
      sent = JSON.parse(String(init?.body)) as Record<string, unknown>;
      return new Response(JSON.stringify({ def_id: "d", name: "n", version: 2 }), { status: 200 });
    }),
  );
  el = document.createElement("div");
  document.body.appendChild(el);
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  vi.unstubAllGlobals();
});

async function fork(kind: IntegrationKind, definition: Record<string, unknown>) {
  await act(async () =>
    root.render(
      <IntegrationEditModal
        kind={kind}
        mode="fork"
        forkSource={{ def_id: "p1", name: "n", version: 1, created_at: "", definition }}
        onClose={() => {}}
        onSaved={() => {}}
      />,
    ),
  );
  const input = el.querySelector<HTMLInputElement>("#int-desc")!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, "why");
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  const buttons = [...el.querySelectorAll<HTMLButtonElement>(".modal-buttons button")];
  await act(async () => buttons.at(-1)!.click());
}

describe("the description an integration is saved with", () => {
  // The server refuses a key a definition does not have; these four have no
  // description, and it was lost before that.
  it.each<[IntegrationKind, Record<string, unknown>]>([
    ["webhook", { delivery: "spawn", agent: "a", auth: { kind: "none" } }],
    ["a2a-agent", { agent_card_url: "https://peer.example/card.json" }],
    ["memory-backend", { kind: "inprocess" }],
    ["document-source", { config: { base_url: "https://peer.example" } }],
  ])("goes beside the overlay (%s)", async (kind, definition) => {
    await fork(kind, definition);
    expect(sent?.description).toBe("why");
    expect(sent?.overlay).not.toHaveProperty("description");
  });

  it("stays in a server card's definition, which has one", async () => {
    await fork("a2a-server-card", { exposed_agents: [{ agent_name: "writer" }] });
    expect(sent?.overlay).toHaveProperty("description", "why");
    expect(sent).not.toHaveProperty("description");
  });
});
