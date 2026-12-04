// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import MaintenanceView from "./MaintenanceView";

// The page is mounted for real against a stubbed repair endpoint that keeps the
// stranded rows, so an apply changes what the next scan reads.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type Group = { scope: string; scope_id: string; rows: number; collisions: number };

function stubServer(initial: Group[]) {
  let groups = initial;
  const bodies: Record<string, unknown>[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      const body = JSON.parse((init?.body as string) ?? "{}") as { tenant?: string; dry_run: boolean; scope_ids?: string[] };
      bodies.push(body);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      const total = (gs: Group[]) => gs.reduce((n, g) => n + g.rows, 0);
      if (!body.tenant) return json({ orphaned: total(groups), collisions: 0, skipped_global: 0, applied: false, moved: 0, candidate_tenants: ["acme", "beta"] });
      const report = {
        tenant: body.tenant,
        orphaned: total(groups),
        collisions: groups.reduce((n, g) => n + g.collisions, 0),
        skipped_global: 3,
        groups,
        applied: false,
        moved: 0,
      };
      if (body.dry_run) return json(report);
      const hit = groups.filter((g) => !body.scope_ids || body.scope_ids.includes(g.scope_id));
      const moved = hit.reduce((n, g) => n + g.rows - g.collisions, 0);
      groups = groups.flatMap((g) => (hit.includes(g) ? (g.collisions > 0 ? [{ ...g, rows: g.collisions }] : []) : [g]));
      return json({ ...report, applied: true, moved });
    }),
  );
  return bodies;
}

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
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

const grid = (el: HTMLElement) => el.querySelector(".console-detail .console-meta-grid")?.textContent ?? "";

async function chooseTenant(el: HTMLElement, v: string) {
  const input = el.querySelector<HTMLInputElement>(".maintenance-tenant")!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, v);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await settle();
}

const GROUPS: Group[] = [
  { scope: "user", scope_id: "u-42", rows: 20, collisions: 0 },
  { scope: "user", scope_id: "u-77", rows: 15, collisions: 2 },
  { scope: "agent", scope_id: "u-42", rows: 2, collisions: 0 },
];

describe("MaintenanceView", () => {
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
    await act(async () => root!.render(<MaintenanceView />));
    await settle();
  }

  it("asks for the tenant before listing anything, and never guesses one", async () => {
    const bodies = stubServer(GROUPS);
    await mount();
    expect(el.querySelector(".maintenance-tenant")).toHaveProperty("value", "");
    expect(el.textContent).toContain("37 rows stranded. Choose the tenant they belong to");
    expect(grid(el)).toContain("candidatesacme, beta");
    expect(bodies).toEqual([{ dry_run: true }]);
    expect(el.querySelector("[role=tree]")).toBeNull();
  });

  it("lists the groups against the chosen tenant, with their collisions", async () => {
    stubServer(GROUPS);
    await mount();
    await chooseTenant(el, "acme");
    expect(rows(el)).toEqual([
      "all stranded rows | 2 collisions | 37",
      "user / u-42 | 20",
      "user / u-77 | 2 collisions | 15",
      "agent / u-42 | 2",
    ]);
    expect(grid(el)).toContain("would move35 rows onto acme");
    expect(el.textContent).toContain("2 scope_ids are stranded");
    expect(el.textContent).toContain("3 global rows stay in place");
  });

  it("moves one group's scope_id and says what it takes along", async () => {
    const bodies = stubServer(GROUPS);
    await mount();
    await chooseTenant(el, "acme");
    await act(async () => row(el, "user / u-42").click());
    expect(grid(el)).toContain("also movesagent / u-42 (2)");
    const apply = [...el.querySelectorAll("button")].find((b) => b.textContent === "Apply")!;
    await act(async () => apply.click());
    await settle();
    expect(bodies).toContainEqual({ tenant: "acme", dry_run: false, scope_ids: ["u-42"] });
    // The moved group is gone; the selection falls back to every row.
    expect(rows(el).map((r) => r.split(" | ")[0])).toEqual(["all stranded rows", "user / u-77"]);
    expect(grid(el)).toContain("last apply22 rows of user / u-42 moved onto acme");
  });

  it("offers no apply when everything collides", async () => {
    stubServer([{ scope: "user", scope_id: "u-77", rows: 2, collisions: 2 }]);
    await mount();
    await chooseTenant(el, "acme");
    const apply = [...el.querySelectorAll("button")].find((b) => b.textContent === "Apply")!;
    expect(apply.disabled).toBe(true);
  });

  it("does not write when the confirmation is declined", async () => {
    const bodies = stubServer(GROUPS);
    vi.stubGlobal("confirm", () => false);
    await mount();
    await chooseTenant(el, "acme");
    const apply = [...el.querySelectorAll("button")].find((b) => b.textContent === "Apply")!;
    await act(async () => apply.click());
    expect(bodies.some((b) => b.dry_run === false)).toBe(false);
  });

  it("says when nothing is stranded", async () => {
    stubServer([]);
    await mount();
    expect(el.textContent).toContain("Nothing stranded: this deployment is not affected.");
  });
});
