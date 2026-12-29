// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { IntegrationDetail } from "../pages/integrations/IntegrationDetail";
import type { IntegrationEntry } from "../pages/integrations/model";
import ScheduleDetailPane from "./ScheduleDetailPane";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | null = null;
afterEach(() => {
  act(() => root?.unmount());
  root = null;
  vi.unstubAllGlobals();
});

// The row a member gets for a definition somebody else holds.
const row = {
  def_id: "d_1",
  name: "digest",
  version: 1,
  created_at: "2026-10-01T00:00:00Z",
  retired: false,
  bootstrapped_from_static: false,
  redacted: true,
  holder: "operator",
  active: true,
};

async function draw(node: React.ReactNode) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).includes("/state")) return new Response("{}", { status: 404 });
      const op = (JSON.parse(String(init?.body)) as { op: string }).op;
      return new Response(JSON.stringify(op === "get" ? row : { name: "digest", versions: [row] }), { status: 200 });
    }),
  );
  const el = document.createElement("div");
  document.body.appendChild(el);
  root = createRoot(el);
  act(() => root!.render(<MemoryRouter>{node}</MemoryRouter>));
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
  return el.textContent ?? "";
}

describe("a definition the caller may not read", () => {
  it("TestScheduleDetailPane_ARedactedScheduleSaysSoAndShowsNoDefaults", async () => {
    const text = await draw(
      <ScheduleDetailPane
        entry={{ name: "digest", source: "dynamic-only", in_static: false, in_substrate: true, active_def_id: "d_1" }}
        onMutated={() => {}}
        onForkTemplate={() => {}}
      />,
    );
    expect(text).toContain("Someone else holds this schedule.");
    expect(text).not.toMatch(/undefined|UTC|forbid|Retire|Fork/);
  });

  it("TestIntegrationDetail_ARedactedWebhookSaysSoAndOffersNoEdit", async () => {
    const text = await draw(
      <IntegrationDetail
        entry={{ family: "webhooks", name: "digest", version_count: 1, active_def_id: "d_1" } as IntegrationEntry}
        onSelectFamily={() => {}}
        onEdit={() => {}}
        onRetire={() => {}}
        showTenant={false}
      />,
    );
    expect(text).toContain("Someone else holds this webhook.");
    expect(text).not.toMatch(/undefined|Retire|Edit/);
  });
});
