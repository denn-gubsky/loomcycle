// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import SectionPage from "./SectionPages";
import { accessCount, shownKinds } from "./ErasureView";

// The erasure page is mounted for real: whether the erase button lifts is decided by
// the report it read and the identifier typed back.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const report = {
  tenant: "acme",
  subject: "alice",
  tier1_covered: { counts: { sessions: 3, memory: 30, documents: 0 }, total: 33 },
  tier2_uncovered: { counts: { usage: 4 }, total: 4 },
  tier3_residue: { rows: 0, sessions_examined: 0 },
  access: { groups: ["ops"], lists: [], tokens: [{ def_id: "tok_1", name: "cli" }] },
};

type Call = { method: string; url: string; body?: string };

function stubServer(): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      calls.push({ method, url, body: typeof init?.body === "string" ? init.body : undefined });
      if (method === "GET" && url.startsWith("/v1/_erasure?")) return new Response(JSON.stringify(report), { status: 200 });
      if (method === "POST" && url.startsWith("/v1/_erasure")) {
        return new Response(
          JSON.stringify({ tenant: "acme", subject: "alice", dry_run: false, deleted: { sessions: 3, memory: 30 }, retained: {} }),
          { status: 200 },
        );
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
  return calls;
}

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function mount(): Promise<{ root: Root; el: HTMLElement }> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () =>
    root.render(
      <MemoryRouter>
        <Routes>
          <Route element={<Outlet context={{ principal: null }} />}>
            <Route path="/" element={<SectionPage id="erasure" />} />
          </Route>
        </Routes>
      </MemoryRouter>,
    ),
  );
  await settle();
  return { root, el };
}

async function type(input: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

function button(el: HTMLElement, text: string): HTMLButtonElement {
  const b = [...el.querySelectorAll("button")].find((x) => x.textContent === text);
  if (!b) throw new Error(`no "${text}" button in: ${el.textContent}`);
  return b;
}

describe("ErasureView", () => {
  let mounted: { root: Root; el: HTMLElement } | null = null;
  afterEach(() => {
    if (mounted) act(() => mounted!.root.unmount());
    mounted?.el.remove();
    mounted = null;
    vi.unstubAllGlobals();
  });

  it("lists each tier with its own count, never a sum, and erases only after the subject is typed back", async () => {
    const calls = stubServer();
    mounted = await mount();
    const el = mounted.el;
    await type(el.querySelector("input[aria-label=Subject]") as HTMLInputElement, "alice");
    await type(el.querySelector("input[aria-label=Tenant]") as HTMLInputElement, "acme");
    await act(async () => button(el, "Report").click());
    await settle();

    const counts = [...el.querySelectorAll("[role=tree] > li > .etree-row .etree-count")].map((c) => c.textContent);
    expect(counts).toEqual(["33", "4", "?", "2"]);
    expect(el.textContent).not.toContain("39");
    // Kinds with nothing in them are not listed.
    const kinds = [...el.querySelectorAll(".etree-children .etree-name")].map((n) => n.textContent);
    expect(kinds).toEqual(["memory", "sessions", "usage", "groups", "tokens"]);

    const erase = button(el, "Erase permanently");
    expect(erase.disabled).toBe(true);
    const confirmBox = el.querySelector(".erasure-confirm input") as HTMLInputElement;
    await type(confirmBox, "alic");
    expect(button(el, "Erase permanently").disabled).toBe(true);
    await type(confirmBox, "alice");
    expect(button(el, "Erase permanently").disabled).toBe(false);

    await act(async () => button(el, "Erase permanently").click());
    await settle();
    const post = calls.find((c) => c.method === "POST")!;
    expect(post.url).toBe("/v1/_erasure?tenant=acme");
    expect(JSON.parse(post.body!)).toEqual({ subject: "alice", dry_run: false, confirm: "alice" });
    // The report is gone: a new erasure needs a new report.
    expect(el.querySelector("[role=tree]")).toBeNull();
    expect(el.textContent).toContain("sessions 3 · memory 30");
  });

  it("marks the report stale and keeps the erase step shut when the subject field changes", async () => {
    stubServer();
    mounted = await mount();
    const el = mounted.el;
    const subject = el.querySelector("input[aria-label=Subject]") as HTMLInputElement;
    await type(subject, "alice");
    await act(async () => button(el, "Report").click());
    await settle();
    await type(el.querySelector(".erasure-confirm input") as HTMLInputElement, "alice");
    await type(subject, "bob");
    expect(el.querySelector(".erasure-stale")?.textContent).toContain("report again for bob");
    expect(button(el, "Erase permanently").disabled).toBe(true);
  });
});

describe("shownKinds / accessCount", () => {
  it("keeps the kinds that hold something, largest first", () => {
    expect(shownKinds({ a: 1, b: 0, c: 5 })).toEqual([
      ["c", 5],
      ["a", 1],
    ]);
    expect(shownKinds(undefined)).toEqual([]);
  });
  it("counts the grants an erasure removes", () => {
    expect(accessCount({ groups: ["g"], lists: ["l1", "l2"], tokens: [] })).toBe(3);
    expect(accessCount(undefined)).toBe(0);
  });
});
