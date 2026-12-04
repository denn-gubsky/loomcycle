// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import RuntimeView, { lastActionText } from "./RuntimeView";

// The page is mounted for real against a stubbed server that keeps the runtime's
// state, so a pause and a resume change what the next poll reads.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function stubServer(opts: { wired?: boolean } = {}): string[] {
  const calls: string[] = [];
  let state = "running";
  let paused = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      calls.push(`${method} ${url}`);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (opts.wired === false) return new Response(JSON.stringify({ error: "pause_not_configured" }), { status: 503 });
      if (url === "/v1/_state") return json({ state, paused_runs_count: paused });
      if (method === "POST" && url === "/v1/_pause") {
        state = "paused";
        paused = 2;
        return json({ state, duration_ms: 120, force_cancelled_count: 0, paused_runs_count: 2, warnings: ["run r1 parked on a pending interrupt"] });
      }
      if (method === "POST" && url === "/v1/_resume") {
        state = "running";
        paused = 0;
        return json({ state, resumed_runs_count: 2 });
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
  return calls;
}

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function button(el: HTMLElement, text: string): HTMLButtonElement | undefined {
  return [...el.querySelectorAll("button")].find((x) => x.textContent === text);
}

const grid = (el: HTMLElement) => el.querySelector(".console-meta-grid")?.textContent ?? "";

describe("RuntimeView", () => {
  let root: Root | null = null;
  let el: HTMLElement;
  beforeEach(() => {
    el = document.createElement("div");
    document.body.appendChild(el);
    vi.stubGlobal("confirm", () => true);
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
          <RuntimeView />
        </MemoryRouter>,
      ),
    );
    await settle();
  }

  it("shows the state with only the action that applies to it", async () => {
    stubServer();
    await mount();
    expect(grid(el)).toContain("staterunning");
    expect(grid(el)).toContain("paused runs0");
    expect(button(el, "Pause")!.disabled).toBe(false);
    expect(button(el, "Resume")!.disabled).toBe(true);
  });

  it("pauses, reports what the server did, then resumes", async () => {
    const calls = stubServer();
    await mount();
    await act(async () => button(el, "Pause")!.click());
    await settle();
    expect(calls).toContain("POST /v1/_pause");
    expect(grid(el)).toContain("statepaused");
    expect(grid(el)).toContain("paused runs2");
    expect(grid(el)).toMatch(/last actionpaused at .*, in 120 ms, 2 runs parked/);
    expect(el.querySelector(".settings-warning")?.textContent).toContain("run r1 parked on a pending interrupt");
    expect(button(el, "Pause")!.disabled).toBe(true);

    await act(async () => button(el, "Resume")!.click());
    await settle();
    expect(calls).toContain("POST /v1/_resume");
    expect(grid(el)).toContain("staterunning");
    expect(grid(el)).toMatch(/last actionresumed at .*, 2 runs released/);
  });

  it("does not pause when the confirmation is declined", async () => {
    const calls = stubServer();
    vi.stubGlobal("confirm", () => false);
    await mount();
    await act(async () => button(el, "Pause")!.click());
    expect(calls).not.toContain("POST /v1/_pause");
  });

  it("says so when the server has no pause manager", async () => {
    stubServer({ wired: false });
    await mount();
    expect(el.textContent).toContain("Pause and resume are not wired on this instance.");
    expect(button(el, "Pause")).toBeUndefined();
  });
});

describe("lastActionText", () => {
  it("names the runs cancelled at the timeout only when there were some", () => {
    const at = new Date(2026, 11, 4, 10, 0);
    expect(lastActionText({ kind: "paused", at, runs: 1, durationMs: 5, forceCancelled: 0 })).toBe(
      `paused at ${at.toLocaleTimeString()}, in 5 ms, 1 run parked`,
    );
    expect(lastActionText({ kind: "paused", at, runs: 3, durationMs: 30000, forceCancelled: 2 })).toContain(
      "2 cancelled at the timeout",
    );
  });
});
