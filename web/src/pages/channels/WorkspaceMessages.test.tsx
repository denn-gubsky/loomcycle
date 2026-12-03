// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { WorkspaceMessages } from "./ChannelDetail";

// The read-only pane of a workspace's channel reads its pages by the
// workspace's id and the channel's name, never by the stored _ws/ name, and
// asks for the next page with the cursor the last one answered.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const msg = (id: string, by?: string) => ({ id, value: { n: id }, published_at: "2026-12-03T00:00:00Z", published_by: by });

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

describe("WorkspaceMessages", () => {
  let root: Root | null = null;
  let el: HTMLElement | null = null;
  afterEach(() => {
    if (root) act(() => root!.unmount());
    el?.remove();
    root = null;
    el = null;
    vi.unstubAllGlobals();
  });

  it("reads the first page, then the next with the cursor it answered", async () => {
    const urls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        urls.push(`${init?.method ?? "GET"} ${url}`);
        const page = url.includes("from_cursor=")
          ? { workspace_id: "ws_1", workspace: "sim", channel: "done", messages: [msg("m3")] }
          : { workspace_id: "ws_1", workspace: "sim", channel: "done", messages: [msg("m1", "_workspace_app"), msg("m2", "_system")], next_cursor: "cur_x_m2" };
        return new Response(JSON.stringify(page), { status: 200 });
      }),
    );
    el = document.createElement("div");
    document.body.appendChild(el);
    root = createRoot(el);
    await act(async () => root!.render(<WorkspaceMessages workspaceID="ws_1" channel="done" />));
    await settle();

    expect(el.textContent).toContain("m1");
    expect(el.textContent).toContain("the application");
    expect(el.textContent).toContain("the runtime");
    const next = [...el.querySelectorAll("button")].find((b) => b.textContent?.startsWith("Next"));
    expect(next).toBeTruthy();
    await act(async () => next!.click());
    await settle();

    expect(el.textContent).toContain("m3");
    expect([...el.querySelectorAll("button")].some((b) => b.textContent?.startsWith("Next"))).toBe(false);
    expect(urls).toEqual([
      "GET /v1/_channels/_workspace/ws_1/done/peek?max_messages=20",
      "GET /v1/_channels/_workspace/ws_1/done/peek?max_messages=20&from_cursor=cur_x_m2",
    ]);
  });

  it("says there are no messages on an empty channel", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ workspace_id: "ws_1", workspace: "sim", channel: "_runtime", messages: [] }), { status: 200 })),
    );
    el = document.createElement("div");
    document.body.appendChild(el);
    root = createRoot(el);
    await act(async () => root!.render(<WorkspaceMessages workspaceID="ws_1" channel="_runtime" />));
    await settle();
    expect(el.textContent).toContain("No messages.");
  });
  it("drops a next page answered after another channel was chosen", async () => {
    let releaseA: (() => void) | null = null;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.includes("/a/peek") && url.includes("from_cursor=")) {
          // A's next page answers only after B is shown.
          await new Promise<void>((r) => (releaseA = r));
          return new Response(JSON.stringify({ workspace_id: "ws_1", workspace: "sim", channel: "a", messages: [msg("late_a")] }), { status: 200 });
        }
        const ch = url.includes("/a/peek") ? "a" : "b";
        const page = { workspace_id: "ws_1", workspace: "sim", channel: ch, messages: [msg(`first_${ch}`)], next_cursor: `cur_${ch}` };
        return new Response(JSON.stringify(page), { status: 200 });
      }),
    );
    el = document.createElement("div");
    document.body.appendChild(el);
    root = createRoot(el);
    await act(async () => root!.render(<WorkspaceMessages workspaceID="ws_1" channel="a" />));
    await settle();
    const next = [...el.querySelectorAll("button")].find((b) => b.textContent?.startsWith("Next"));
    await act(async () => next!.click());
    await act(async () => root!.render(<WorkspaceMessages workspaceID="ws_1" channel="b" />));
    await settle();
    expect(el.textContent).toContain("first_b");
    expect(el.textContent).not.toContain("first_a");
    await act(async () => releaseA!());
    await settle();
    expect(el.textContent).not.toContain("late_a");
    expect(el.textContent).toContain("first_b");
  });
});
