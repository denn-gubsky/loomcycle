// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import ActivityMonitor from "./ActivityMonitor";

// The page is mounted for real against a stubbed server: the rows' values, the
// queue mark and the live-only metrics come from what the sampler returned.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const MB = 1024 * 1024;
const now = Date.now();
const at = (secAgo: number) => new Date(now - secAgo * 1000).toISOString();

function sample(secAgo: number, o: Record<string, unknown> = {}) {
  return {
    sampled_at: at(secAgo),
    active_runs: 2,
    queued_runs: 0,
    loomcycle_rss_bytes: 64 * MB,
    loomcycle_heap_alloc_bytes: 10 * MB,
    loomcycle_heap_inuse_bytes: 12 * MB,
    loomcycle_num_goroutines: 118,
    loomcycle_cpu_pct_x100: 300,
    ...o,
  };
}

function stubServer(opts: { metricsEnabled?: boolean; host?: boolean } = {}): string[] {
  const urls: string[] = [];
  const host = opts.host ? { system_cpu_pct_x100: 2000, system_mem_used_mb: 4096, system_mem_available_mb: 2048 } : {};
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      urls.push(url);
      if (url === "/healthz") return new Response(JSON.stringify({ ok: true, metrics_enabled: opts.metricsEnabled ?? true }), { status: 200 });
      if (url.startsWith("/v1/_metrics/samples")) {
        return new Response(JSON.stringify({ samples: [sample(10, host), sample(5, { queued_runs: 3, ...host })] }), { status: 200 });
      }
      if (url.startsWith("/v1/_metrics/summary")) {
        return new Response(
          JSON.stringify({
            period: "1h",
            buckets: [{ at: at(600), mean_rss_bytes: 80 * MB, max_rss_bytes: 90 * MB, p95_cpu_pct_x100: 700, active_runs_max: 5, sample_count: 10 }],
          }),
          { status: 200 },
        );
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
  return urls;
}

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function rows(el: HTMLElement): Record<string, string> {
  const out: Record<string, string> = {};
  for (const r of el.querySelectorAll("[role=tree] .etree-row")) {
    out[r.querySelector(".etree-name")!.textContent!] = r.querySelector(".etree-count")?.textContent ?? "";
  }
  return out;
}

function row(el: HTMLElement, name: string): HTMLElement {
  const n = [...el.querySelectorAll("[role=tree] .etree-name")].find((x) => x.textContent === name);
  if (!n) throw new Error(`no "${name}" row`);
  return n.closest(".etree-row") as HTMLElement;
}

function button(el: HTMLElement, text: string): HTMLButtonElement {
  const b = [...el.querySelectorAll("button")].find((x) => x.textContent === text);
  if (!b) throw new Error(`no "${text}" button in: ${el.textContent}`);
  return b;
}

describe("ActivityMonitor", () => {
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
    await act(async () => root!.render(<ActivityMonitor />));
    await settle();
  }

  it("lists each metric with its newest value and marks a queue", async () => {
    stubServer();
    await mount();
    expect(rows(el)).toEqual({ memory: "64 MB", runs: "2", CPU: "3.0%", goroutines: "118", heap: "10 MB" });
    expect(el.querySelector(".console-mark-warn")?.textContent).toBe("3 queued");
    // Memory opens first, with its numbers beside the chart.
    expect(el.querySelector(".console-detail")?.textContent).toContain("now64 MB");
    await act(async () => row(el, "runs").click());
    expect(el.querySelector(".console-meta-grid")?.textContent).toContain("active now2queued now3");
  });

  it("shows the host row and the host CPU switch only when the server sends host figures", async () => {
    stubServer({ host: true });
    await mount();
    expect(rows(el)["host memory"]).toBe("4.00 GB");
    await act(async () => row(el, "CPU").click());
    expect(el.querySelector(".activity-host-toggle")).not.toBeNull();
  });

  it("marks the live-only metrics in a summary window and offers the live one", async () => {
    const urls = stubServer();
    await mount();
    await act(async () => button(el, "1h").click());
    await settle();
    expect(urls.some((u) => u === "/v1/_metrics/summary?period=1h")).toBe(true);
    const r = rows(el);
    expect(r.memory).toBe("80 MB");
    expect(r.goroutines).toBe("live only");
    await act(async () => row(el, "goroutines").click());
    await act(async () => button(el, "Show live").click());
    await settle();
    expect(button(el, "live").getAttribute("aria-pressed")).toBe("true");
    expect(rows(el).goroutines).toBe("118");
  });

  it("says how to turn the sampler on when it is off", async () => {
    const urls = stubServer({ metricsEnabled: false });
    await mount();
    expect(el.textContent).toContain("set metrics.enabled: true");
    expect(el.querySelector("[role=tree]")).toBeNull();
    expect(urls.filter((u) => u.startsWith("/v1/_metrics")).length).toBeLessThanOrEqual(1);
  });
});
