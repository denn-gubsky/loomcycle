// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import SnapshotsView from "./SnapshotsView";

// The page is mounted for real against a stubbed server: the list, the selected
// snapshot's contents and the actions all go through the requests it makes.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const A = { id: "snap_a", created_at: "2026-12-04T07:00:00.000Z", label: "nightly", schema_version: 42, byte_size: 2048 };
const B = { id: "snap_b", created_at: "2026-12-03T07:00:00.000Z", schema_version: 42, byte_size: 512 };

const ENVELOPES: Record<string, unknown> = {
  snap_a: {
    schema_version: 42,
    checksum: "sha256:abc",
    sections: {
      agent_defs: { version: "1", entries: [{}, {}, {}] },
      acl: { version: "1", lists: [{}], groups: [{}], members: [], bindings: [] },
      channels: { version: "1", entries: [] },
      capture_findings: {
        version: "1",
        entries: [{ section: "mcp_server_defs", name: "github", field: "body.headers.Authorization", detector: "credential-header-name" }],
      },
    },
  },
  snap_b: { schema_version: 42, sections: { agent_defs: { version: "1", entries: [] } } },
};

interface Call {
  method: string;
  url: string;
  body?: string;
}

function stubServer(): Call[] {
  const calls: Call[] = [];
  let list = [A, B];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      calls.push({ method, url, body: init?.body as string | undefined });
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (method === "GET" && url.startsWith("/v1/_snapshots?")) return json({ entries: list });
      if (method === "POST" && url === "/v1/_snapshots") {
        const c = { id: "snap_c", created_at: "2026-12-04T08:00:00.000Z", label: "before upgrade", schema_version: 42, byte_size: 4096 };
        list = [c, ...list];
        ENVELOPES.snap_c = { schema_version: 42, sections: { memory: { version: "1", entries: [{}] } } };
        return json(c);
      }
      const m = url.match(/^\/v1\/_snapshots\/([^/?]+)(\/restore)?$/);
      if (m) {
        const id = decodeURIComponent(m[1]!);
        if (method === "DELETE") {
          list = list.filter((s) => s.id !== id);
          return new Response(null, { status: 204 });
        }
        if (method === "POST" && m[2]) return json({ restored: { agent_defs_restored: 3 }, warnings: [] });
        const row = list.find((s) => s.id === id);
        return json({ ...row, json_content: ENVELOPES[id] });
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
  return calls;
}

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function names(el: HTMLElement): string[] {
  return [...el.querySelectorAll("[role=tree] .etree-name")].map((n) => n.textContent ?? "");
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

const detail = (el: HTMLElement) => el.querySelector(".console-detail")?.textContent ?? "";

describe("SnapshotsView", () => {
  let root: Root | null = null;
  let el: HTMLElement;
  beforeEach(() => {
    localStorage.clear();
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
    await act(async () => root!.render(<SnapshotsView />));
    await settle();
  }

  it("lists the snapshots and opens the newest with its contents", async () => {
    stubServer();
    await mount();
    expect(names(el)).toEqual(["nightly", "snap_b"]);
    expect(row(el, "nightly").querySelector(".etree-count")?.textContent).toBe("2.0 KiB");
    const d = detail(el);
    expect(d).toContain("idsnap_a");
    expect(d).toContain("checksumsha256, verified on restore");
    // Non-empty sections with their row counts; the empty ones named apart.
    const grids = el.querySelectorAll(".console-detail .console-meta-grid");
    expect(grids[1]?.textContent).toBe("agent_defs3acl2");
    expect(d).toContain("empty: channels");
    expect(el.querySelector(".settings-warning")?.textContent).toContain(
      "mcp_server_defs: github, field body.headers.Authorization (credential-header-name)",
    );
  });

  it("reads another snapshot's envelope when it is selected", async () => {
    const calls = stubServer();
    await mount();
    await act(async () => row(el, "snap_b").click());
    await settle();
    expect(calls.some((c) => c.url === "/v1/_snapshots/snap_b")).toBe(true);
    expect(detail(el)).toContain("Every section is empty.");
    expect(detail(el)).toContain("checksumnone: restored unverified");
  });

  it("captures with a description and selects the new snapshot", async () => {
    const calls = stubServer();
    await mount();
    const input = el.querySelector<HTMLInputElement>(".snapshot-capture input")!;
    await act(async () => {
      const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
      set.call(input, "before upgrade");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => button(el, "Capture").click());
    await settle();
    expect(calls.find((c) => c.method === "POST" && c.url === "/v1/_snapshots")?.body).toBe(JSON.stringify({ label: "before upgrade" }));
    expect(names(el)[0]).toBe("before upgrade");
    expect(detail(el)).toContain("idsnap_c");
    expect(el.querySelector(".settings-ok")?.textContent).toContain("captured snap_c (4.0 KiB)");
  });

  it("restores the selected snapshot by id", async () => {
    const calls = stubServer();
    await mount();
    await act(async () => button(el, "Restore").click());
    await settle();
    const r = calls.find((c) => c.method === "POST" && c.url === "/v1/_snapshots/snap_a/restore");
    expect(r?.body).toBe(JSON.stringify({ include_history: false }));
  });

  it("deletes the selected snapshot and moves to the next", async () => {
    const calls = stubServer();
    await mount();
    await act(async () => button(el, "Delete").click());
    await settle();
    expect(calls.some((c) => c.method === "DELETE" && c.url === "/v1/_snapshots/snap_a")).toBe(true);
    expect(names(el)).toEqual(["snap_b"]);
    expect(detail(el)).toContain("idsnap_b");
  });

  it("does nothing when a delete is not confirmed", async () => {
    const calls = stubServer();
    vi.stubGlobal("confirm", () => false);
    await mount();
    await act(async () => button(el, "Delete").click());
    expect(calls.some((c) => c.method === "DELETE")).toBe(false);
    expect(names(el)).toEqual(["nightly", "snap_b"]);
  });
});
