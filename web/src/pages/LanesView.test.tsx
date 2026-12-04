// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import LanesView from "./LanesView";

// The page is mounted for real against a stubbed /v1/_concurrency/stats.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const lane = (o: Record<string, number> = {}) => ({
  max_concurrent: 4,
  active: 2,
  reserved: 1,
  queued: 0,
  queued_background: 0,
  grants: 118,
  preemptions: 2,
  ...o,
});

const STATS = {
  active: 3,
  queued: 1,
  lent: 1,
  per_user: { alice: 2, bob: 1 },
  providers: {
    "ollama-local": { active: 0, queued: 0, models_in_flight: { "qwen3:latest@65536": 1 } },
    anthropic: {
      active: 2,
      queued: 3,
      lanes: { decision: lane({ active: 0, max_concurrent: 2, reserved: 0 }), chat: lane({ queued: 3, queued_background: 1 }) },
      models_in_flight: { "claude-sonnet": 4 },
    },
  },
};

function stubServer(reply: { status: number; body: unknown }) {
  const fetch = vi.fn(async () => new Response(JSON.stringify(reply.body), { status: reply.status }));
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function rows(el: HTMLElement): string[] {
  return [...el.querySelectorAll("[role=tree] .etree-row")].map((r) =>
    [r.querySelector(".etree-name")?.textContent, r.querySelector(".console-mark")?.textContent, r.querySelector(".etree-count")?.textContent]
      .filter(Boolean)
      .join(" | "),
  );
}

function row(el: HTMLElement, name: string): HTMLElement {
  const n = [...el.querySelectorAll("[role=tree] .etree-name")].find((x) => x.textContent === name);
  if (!n) throw new Error(`no "${name}" row`);
  return n.closest(".etree-row") as HTMLElement;
}

const detail = (el: HTMLElement) => el.querySelector(".console-detail")?.textContent ?? "";

describe("LanesView", () => {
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
    await act(async () => root!.render(<LanesView />));
    await settle();
  }

  it("lists the run queue, then each provider with its lanes, marking what waits", async () => {
    stubServer({ status: 200, body: STATS });
    await mount();
    expect(rows(el)).toEqual([
      "run queue | 1 queued | 3",
      "anthropic | 3 queued | 2 / 4",
      "chat | 3 queued | 2 / 4",
      "decision | 0 / 2",
      "ollama-local | 1 model",
    ]);
    // The run queue opens first, with the runs per user.
    expect(detail(el)).toContain("active3queued1lent1");
    expect(detail(el)).toContain("alice2bob1");
  });

  it("shows a provider's lanes and models, and opens a lane from its table", async () => {
    stubServer({ status: 200, body: STATS });
    await mount();
    await act(async () => row(el, "anthropic").click());
    expect(detail(el)).toContain("laneschat, decision");
    expect(detail(el)).toContain("claude-sonnet4 calls");
    const chatRow = [...el.querySelectorAll(".lanes-table tbody tr")].find((r) => r.firstElementChild?.textContent === "chat") as HTMLElement;
    await act(async () => chatRow.click());
    expect(el.querySelector(".console-detail .console-meta-grid")?.textContent).toBe(
      "active2 / 4reserved1queued3background1 of the queuedgrants118preemptions2",
    );
    expect(el.querySelector("[aria-selected=true] > .etree-row .etree-name")?.textContent).toBe("chat");
  });

  it("folds a provider's lanes", async () => {
    stubServer({ status: 200, body: STATS });
    await mount();
    await act(async () => (row(el, "anthropic").querySelector(".etree-caret") as HTMLButtonElement).click());
    expect(rows(el).map((r) => r.split(" | ")[0])).toEqual(["run queue", "anthropic", "ollama-local"]);
  });

  it("says when the server has no concurrency accounting or the viewer is no admin", async () => {
    stubServer({ status: 503, body: { code: "concurrency_not_wired" } });
    await mount();
    expect(el.textContent).toContain("Concurrency accounting is not wired on this instance.");
    act(() => root!.unmount());
    root = null;
    stubServer({ status: 403, body: null });
    await mount();
    expect(el.textContent).toContain("Lane counts are visible to an operator admin only.");
    expect(el.querySelector("[role=tree]")).toBeNull();
  });

  it("stops polling while paused", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    try {
      const fetch = stubServer({ status: 200, body: STATS });
      await mount();
      const pause = [...el.querySelectorAll("button")].find((b) => b.textContent === "Pause")!;
      await act(async () => pause.click());
      const n = fetch.mock.calls.length;
      await act(async () => vi.advanceTimersByTime(10_000));
      expect(fetch.mock.calls.length).toBe(n);
      expect(el.querySelector(".console-toolbar .console-tree-count")?.textContent).toBe("paused");
    } finally {
      vi.useRealTimers();
    }
  });
});
