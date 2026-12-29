// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import HealthView from "./HealthView";

// The health page is mounted for real: the configured teams are what an operator
// has besides the boot log to learn that a configured team was not written (RFC GS).

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const HEALTH = { ok: true, version: "v1.200.0", commit: "abc123", uptime_seconds: 7500, metrics_enabled: false };

function stub(health: unknown, teams: unknown | null, authoring?: unknown) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/healthz") return new Response(JSON.stringify(health), { status: 200 });
      if (url === "/v1/_config/teams" && teams !== null) return new Response(JSON.stringify(teams), { status: 200 });
      if (url === "/v1/_code_authoring" && authoring) return new Response(JSON.stringify(authoring), { status: 200 });
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

async function settle() {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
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

describe("HealthView", () => {
  let root: Root | null = null;
  let el: HTMLElement;
  beforeEach(() => {
    localStorage.clear();
    el = document.createElement("div");
    document.body.appendChild(el);
  });
  afterEach(() => {
    if (root) act(() => root!.unmount());
    root = null;
    el.remove();
    vi.unstubAllGlobals();
  });

  async function mount() {
    root = createRoot(el);
    await act(async () =>
      root!.render(
        <MemoryRouter>
          <HealthView />
        </MemoryRouter>,
      ),
    );
    await settle();
  }

  it("opens on the server with its build and uptime", async () => {
    stub(HEALTH, { teams: [] });
    await mount();
    expect(names(el)).toEqual(["Server", "Configured teams"]);
    expect(detail(el)).toContain("v1.200.0");
    expect(detail(el)).toContain("abc123");
    expect(detail(el)).toContain("2h 5m");
  });

  it("says who may store code, and lists the code no operator vouched for", async () => {
    stub(HEALTH, { teams: [] }, {
      value: "member", explicit: true, reason: "x", principals: 3, sign_in_gate: false, open_for_several: true,
      definitions: { total: 2, unvouched: [{ tenant_id: "acme", family: "agent", name: "sorter", version: 4, def_id: "d1", author: "member" }] },
    });
    await mount();
    expect(detail(el)).toContain("Who may store code");
    expect(detail(el)).toContain("Several people use this server");
    expect(detail(el)).toContain("acme: agent/sorter v4 saved by a member");
  });

  it("marks a team that was not written and opens it with its reason", async () => {
    stub(HEALTH, {
      teams: [
        { name: "sdlc", status: "written", active_def_id: "td_1" },
        { name: "release", status: "conflict", active_def_id: "td_2", detail: "made over the API" },
      ],
    });
    await mount();
    expect(row(el, "Configured teams").textContent).toContain("1 not written");
    expect(row(el, "release").textContent).toContain("conflict");
    expect(row(el, "sdlc").querySelector(".console-mark")).toBeNull();
    await act(async () => row(el, "release").click());
    expect(detail(el)).toContain("made over the API");
    expect(detail(el)).toContain("td_2");
    expect(el.querySelector(".console-detail .status-warn")?.textContent).toBe("conflict");
  });

  it("lists the removed items stored definitions still name, with this replica's run counts", async () => {
    stub(HEALTH, { teams: [], deprecations: { config: [], runs: [{ kind: "tool", name: "Bashbox", count: 3 }] } });
    await mount();
    expect(names(el)).toContain("Removed items");
    await act(async () => row(el, "Removed items").click());
    expect(el.querySelector(".deprecations-config")).toBeNull();
    expect(el.querySelector(".deprecations-runs")?.textContent).toContain("Bashbox");
    expect(el.querySelector(".deprecations-runs")?.textContent).toContain("3 runs");
  });

  it("shows no removed items when no run named one", async () => {
    stub(HEALTH, { teams: [], deprecations: { config: [], runs: [] } });
    await mount();
    expect(names(el)).not.toContain("Removed items");
  });

  it("shows the server alone when the server has no teams route", async () => {
    stub(HEALTH, null);
    await mount();
    expect(names(el)).toEqual(["Server"]);
    expect(detail(el)).toContain("v1.200.0");
  });

  it("lists a cluster's replicas and marks this one", async () => {
    stub(
      {
        ...HEALTH,
        replica_id: "r-a",
        replicas: [
          { id: "r-a", hostname: "host-a", started_at: "2026-01-01T00:00:00Z", last_heartbeat_at: new Date().toISOString(), version: "v1" },
          { id: "r-b", hostname: "host-b", started_at: "2026-01-01T00:00:00Z", last_heartbeat_at: new Date().toISOString(), version: "v1" },
        ],
      },
      null,
    );
    await mount();
    expect(names(el)).toEqual(["Server", "Replicas", "r-a", "r-b"]);
    expect(row(el, "r-a").textContent).toContain("this replica");
    await act(async () => row(el, "r-b").click());
    expect(detail(el)).toContain("host-b");
  });

  it("shows the server's warnings", async () => {
    stub({ ...HEALTH, warnings: ["grant temp_file_limit"] }, { teams: [] });
    await mount();
    expect(row(el, "Server").textContent).toContain("1 warning");
    expect(el.querySelector(".health-warnings")?.textContent).toContain("grant temp_file_limit");
  });
});
