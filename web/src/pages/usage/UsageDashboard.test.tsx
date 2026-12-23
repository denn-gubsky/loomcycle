// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes, useLocation } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import UsageDashboard from "./UsageDashboard";

// The Usage page is mounted for real, against a stubbed /v1/_usage: the tree
// lists the reports with the active one's rows, a row opens alone with its own
// use over time, and narrowing to it is a button on that detail.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

// recharts measures its container; happy-dom has no ResizeObserver.
class RO {
  observe() {}
  unobserve() {}
  disconnect() {}
}

const USERS = [
  { user: "u-0", cost: 0.3 },
  { user: "u-1", cost: 0.2 },
  { user: "u-2", cost: 0.1 },
];

function agg(extra: Record<string, unknown>, cost: number) {
  return {
    input_tokens: 100,
    output_tokens: 10,
    cache_creation_tokens: 0,
    cache_read_tokens: 0,
    cost,
    currency: "USD",
    call_count: 4,
    unpriced_calls: 0,
    ...extra,
  };
}

function stub(media?: { enabled: boolean; used_bytes: number }): string[] {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      urls.push(url);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url.startsWith("/v1/_usage?")) {
        const q = new URLSearchParams(url.slice(url.indexOf("?") + 1));
        const group = q.get("group_by") ?? "";
        const only = q.get("user")?.split(",");
        const period = q.get("bucket") ? { period: "2026-12-04" } : {};
        if (group.includes("user")) {
          const rows = USERS.filter((u) => !only || only.includes(u.user)).map((u) =>
            agg({ user_id: u.user, tenant_id: "", ...period }, u.cost),
          );
          return json({ group_by: group.split(","), rows });
        }
        return json({ group_by: [group], rows: [agg({ class: "foreground", credential_source: "operator" }, 0.6)] });
      }
      if (url.startsWith("/v1/_usage/media")) return media ? json({ tenant_id: "acme", limit_bytes: 2 * 1024 ** 3, ...media }) : new Response("forbidden", { status: 403 });
      if (url.startsWith("/v1/_limits")) return json({ limits: [] });
      if (url.startsWith("/v1/_users")) return json({ users: [] });
      return new Response("404 page not found", { status: 404 });
    }),
  );
  return urls;
}

async function settle() {
  for (let i = 0; i < 10; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function names(el: HTMLElement): string[] {
  return [...el.querySelectorAll("[role=tree] .etree-name")].map((n) => n.textContent ?? "");
}

function row(el: HTMLElement, name: string): HTMLElement {
  const n = [...el.querySelectorAll("[role=tree] .etree-name")].find((x) => x.textContent === name);
  if (!n) throw new Error(`no "${name}" row`);
  return n.closest(".etree-row") as HTMLElement;
}

const crumbs = (el: HTMLElement) => el.querySelector(".console-detail .console-crumbs, .console-detail header")?.textContent ?? "";
const detail = (el: HTMLElement) => el.querySelector(".console-detail")?.textContent ?? "";

let where = "";
function Where() {
  const l = useLocation();
  where = l.pathname + l.search;
  return null;
}

describe("UsageDashboard", () => {
  let root: Root | null = null;
  let el: HTMLElement;
  beforeEach(() => {
    localStorage.clear();
    vi.stubGlobal("ResizeObserver", RO);
    el = document.createElement("div");
    document.body.appendChild(el);
  });
  afterEach(() => {
    if (root) act(() => root!.unmount());
    root = null;
    el.remove();
    vi.unstubAllGlobals();
  });

  async function mount(at: string) {
    root = createRoot(el);
    await act(async () =>
      root!.render(
        <MemoryRouter initialEntries={[at]}>
          <Routes>
            <Route element={<Outlet context={{ principal: null, focusTenant: "" }} />}>
              <Route
                path="/usage/:tab?"
                element={
                  <>
                    <UsageDashboard />
                    <Where />
                  </>
                }
              />
            </Route>
          </Routes>
        </MemoryRouter>,
      ),
    );
    await settle();
  }

  it("lists the reports in the tree, the active one opened to its rows by cost", async () => {
    stub();
    await mount("/usage/users");
    expect(names(el)).toEqual(["overview", "models", "providers", "tiers", "users", "u-0", "u-1", "u-2", "tenants", "background"]);
    expect(el.querySelector(".usage-tabs")).toBeNull();
    expect(row(el, "u-1").textContent).toContain("0.2000 USD");
    expect(crumbs(el)).toContain("users");
  });

  it("shows how full one tenant's media store is, and only there", async () => {
    const figure = () => [...el.querySelectorAll(".usage-stat")].find((x) => x.textContent?.includes("surface media stored"));
    const asked = stub({ enabled: true, used_bytes: 1.9 * 1024 ** 3 });
    await mount("/usage/overview?tenant=acme");
    expect(asked).toContain("/v1/_usage/media?tenant=acme");
    expect(figure()?.textContent).toContain("1.90 GiB of 2.00 GiB");
    expect(figure()?.className).toContain("usage-warn");
    act(() => root!.unmount());

    // Every tenant at once has no one store, and a member may read none.
    const all = stub({ enabled: true, used_bytes: 5 });
    await mount("/usage/overview");
    expect(all.some((u) => u.startsWith("/v1/_usage/media"))).toBe(false);
    act(() => root!.unmount());
    stub();
    await mount("/usage/overview?tenant=acme");
    expect(figure()).toBeUndefined();
    act(() => root!.unmount());
    stub({ enabled: false, used_bytes: 0 });
    await mount("/usage/overview?tenant=acme");
    expect(figure()).toBeUndefined();
    expect(el.querySelector(".usage-stat")).not.toBeNull();
  });

  it("opens a row alone, with its figures and its own use over time", async () => {
    const urls = stub();
    await mount("/usage/users");
    await act(async () => row(el, "u-1").click());
    await settle();
    expect(where).toBe("/usage/users?item=%2Fu-1");
    expect(detail(el)).toContain("u-1");
    expect(detail(el)).toContain("of the report");
    // The row's chart is fetched narrowed to it.
    expect(urls.some((u) => u.includes("bucket=") && u.includes("user=u-1"))).toBe(true);
  });

  it("narrows every report to the open row from its detail, then offers it no more", async () => {
    stub();
    await mount("/usage/users?item=%2Fu-1");
    const button = [...el.querySelectorAll<HTMLButtonElement>(".console-detail button")].find((b) =>
      b.textContent?.startsWith("Narrow to this"),
    );
    expect(button?.disabled).toBe(false);
    await act(async () => button!.click());
    await settle();
    expect(where).toContain("user=u-1");
    expect(names(el)).toEqual(["overview", "models", "providers", "tiers", "users", "u-1", "tenants", "background"]);
    const again = [...el.querySelectorAll<HTMLButtonElement>(".console-detail button")].find((b) =>
      b.textContent?.startsWith("Narrow to this"),
    );
    expect(again?.disabled).toBe(true);
  });

  it("opens a table row in its detail rather than narrowing", async () => {
    stub();
    await mount("/usage/users");
    const tr = [...el.querySelectorAll<HTMLTableRowElement>(".usage-table tbody tr")].find((r) => r.textContent?.includes("u-2"));
    await act(async () => tr!.click());
    await settle();
    expect(where).toBe("/usage/users?item=%2Fu-2");
    expect(where).not.toContain("user=");
  });

  it("falls back to the report when the open row is not in it", async () => {
    stub();
    await mount("/usage/users?item=%2Fu-9");
    expect(el.querySelector("[role=tree] .is-selected .etree-name, [role=tree] [aria-selected=true] .etree-name")?.textContent).toBe("users");
  });
});
