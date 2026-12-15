// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import DesignsView, { parseDesignText } from "./DesignsView";

// The page is mounted for real: its list, its editor and its live preview are
// all answers of POST /v1/_designsystemdef, told apart by op.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const resolved = {
  label: "Brand",
  tokens: { "font-body": "system-ui, sans-serif", "size-base": "16px", radius: "12px", gap: "12px" },
  attrs: { density: "comfortable" },
  themes: {
    light: {
      scheme: "light",
      label: "Light",
      tokens: { bg: "#ffffff", fg: "#1d2330", accent: "#0b6e4f", "accent-fg": "#ffffff", "series-1": "#0b6e4f" },
    },
    dark: { scheme: "dark", label: "Dark", tokens: { bg: "#12151c", fg: "#e7eaf1", accent: "#7c97ff" } },
  },
  theme_order: ["light", "dark"],
  default_theme: "auto",
};

type Call = { op: string; body: Record<string, unknown> };

function stubServer(answer: (body: Record<string, unknown>) => Response): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      // The fonts panel below the editor lists the tenant's fonts; it has its
      // own test (designs/FontsPanel.test.tsx).
      if (String(input) === "/v1/_fontdef") return ok({ names: [], used_bytes: 0, limit_bytes: 33554432 });
      expect(String(input)).toBe("/v1/_designsystemdef");
      const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
      calls.push({ op: String(body.op), body });
      return answer(body);
    }),
  );
  return calls;
}

const ok = (body: unknown) => new Response(JSON.stringify(body), { status: 200 });

async function settle(ms = 0) {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, ms)));
}

async function mount(): Promise<{ root: Root; el: HTMLElement }> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () =>
    root.render(
      <MemoryRouter>
        <DesignsView />
      </MemoryRouter>,
    ),
  );
  await settle();
  return { root, el };
}

function button(el: HTMLElement, text: string): HTMLButtonElement {
  const b = [...el.querySelectorAll("button")].find((x) => x.textContent?.trim() === text);
  if (!b) throw new Error(`no "${text}" button in: ${el.textContent}`);
  return b;
}

describe("DesignsView", () => {
  let mounted: { root: Root; el: HTMLElement } | null = null;
  afterEach(() => {
    if (mounted) act(() => mounted!.root.unmount());
    mounted?.el.remove();
    mounted = null;
    vi.unstubAllGlobals();
  });

  it("starts a design from a built-in, previews the server's check of it and stores it with create", async () => {
    const calls = stubServer((b) => {
      switch (b.op) {
        case "list":
          return ok(b.name ? { name: b.name, versions: [] } : { names: [] });
        case "get":
          return ok({ name: "loom", builtin: true, definition: { name: "loom", label: "Loom", density: "comfortable" } });
        case "check":
          return ok({ ok: true, resolved, content_sha256: "ab" });
        case "create":
          return ok({ def_id: "dsd_1", name: b.name, version: 1, content_sha256: "ab", created_at: "", retired: false });
      }
      return new Response("{}", { status: 400 });
    });
    mounted = await mount();
    const el = mounted.el;
    expect(el.textContent).toContain("No stored designs yet");

    await act(async () => button(el, "New design").click());
    await settle();
    const textarea = el.querySelector("textarea")!;
    // The built-in's own name is left out: the design is stored under the name in the box.
    expect(JSON.parse(textarea.value)).toEqual({ label: "Loom", density: "comfortable" });

    const name = el.querySelector("input.mono") as HTMLInputElement;
    await act(async () => {
      const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
      set.call(name, "brand");
      name.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await settle(150);
    const check = calls.find((c) => c.op === "check");
    expect(check?.body).toMatchObject({ design: { label: "Loom" } });
    const page = el.querySelector("[data-testid=design-preview-page]") as HTMLElement;
    expect(page.style.background).toContain("#ffffff");

    // Another theme is drawn on the spot, with no new check.
    const checks = calls.filter((c) => c.op === "check").length;
    await act(async () => button(el, "Dark").click());
    expect((el.querySelector("[data-testid=design-preview-page]") as HTMLElement).style.background).toContain("#12151c");
    expect(calls.filter((c) => c.op === "check").length).toBe(checks);

    await act(async () => button(el, "Save version").click());
    await settle();
    const create = calls.find((c) => c.op === "create");
    expect(create?.body).toMatchObject({ name: "brand", promote: true, design: { label: "Loom" } });
    expect(el.textContent).toContain("Stored version 1.");
  });

  it("shows the runtime's refusal of the design and keeps Save off", async () => {
    stubServer((b) => {
      if (b.op === "list") return ok({ names: [] });
      if (b.op === "get") return ok({ name: "loom", builtin: true, definition: { label: "Loom" } });
      return new Response(
        JSON.stringify({ code: "tool_refused", tool: "DesignSystemDef", error: 'check: low_contrast: theme "light": fg on bg is 1.30:1' }),
        { status: 422 },
      );
    });
    mounted = await mount();
    const el = mounted.el;
    await act(async () => button(el, "New design").click());
    await settle(150);
    expect(el.textContent).toContain("The runtime refuses this design");
    expect(el.textContent).toContain("low_contrast");
    expect(button(el, "Save version").disabled).toBe(true);
  });

  it("opens a stored design at its active version and forks it on save", async () => {
    const calls = stubServer((b) => {
      switch (b.op) {
        case "list":
          return b.name
            ? ok({ name: "brand", versions: [{ def_id: "dsd_2", name: "brand", version: 2, content_sha256: "x", created_at: "", retired: false }] })
            : ok({ names: [{ name: "brand", version_count: 2, live_version_count: 2, latest_version: 2, active_def_id: "dsd_2", active_version: 2, last_updated: "" }] });
        case "get":
          return ok({ def_id: "dsd_2", name: "brand", version: 2, definition: { label: "Brand" } });
        case "check":
          return ok({ ok: true, resolved, content_sha256: "ab" });
        case "fork":
          return ok({ def_id: "dsd_3", name: "brand", version: 3, content_sha256: "y", created_at: "", retired: false });
      }
      return new Response("{}", { status: 400 });
    });
    mounted = await mount();
    const el = mounted.el;
    expect(el.textContent).toContain("active v2");
    await act(async () => (el.querySelector(".designs-item") as HTMLButtonElement).click());
    await settle(150);
    expect(calls.find((c) => c.op === "get")?.body).toMatchObject({ def_id: "dsd_2" });
    await act(async () => button(el, "Save version").click());
    await settle();
    expect(calls.find((c) => c.op === "fork")?.body).toMatchObject({ name: "brand", promote: false });
  });

  it("parses the editor's text or says why it cannot", () => {
    expect(parseDesignText('{"a":1}')).toEqual({ ok: true, value: { a: 1 } });
    expect(parseDesignText("{").ok).toBe(false);
  });
});
