// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import SyncPanel, { FolderSyncList, syncReportLines } from "./SyncPanel";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
});

const binding = {
  bound: true,
  document_id: "d1",
  source: "repo",
  remote_ref: "main:docs/guide.md",
  kind: "git",
  direction: "both",
  conflict_rule: "hold",
  auto: true,
  state: "conflicts",
  last_outcome: "ok",
};

const conflict = {
  id: "c1",
  document_id: "d1",
  anchor: "usage",
  rule: "hold",
  kept: "neither",
  state: "open",
  base: { body: "run it" },
  local: { title: "Usage", body: "run it here" },
  remote: { title: "Usage", body: "run it there" },
  updated_at: 1,
};

type Call = Record<string, unknown>;

// stubDocument answers each Document op the panel sends and records the bodies.
function stubDocument(answers: Record<string, unknown>): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_url: string, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body)) as Call;
      calls.push(body);
      return new Response(JSON.stringify(answers[String(body.op)] ?? {}), { status: 200 });
    }),
  );
  return calls;
}

async function mount(el: React.ReactElement) {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  act(() => root!.render(el));
  await settle();
}

async function settle() {
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

function button(label: string): HTMLButtonElement {
  const b = [...host!.querySelectorAll("button")].find((x) => x.textContent === label);
  if (!b) throw new Error(`no button ${label}: ${host!.innerHTML}`);
  return b as HTMLButtonElement;
}

describe("SyncPanel", () => {
  it("shows a bound document's binding and its open conflicts side by side", async () => {
    stubDocument({ get_binding: binding, list_conflicts: { conflicts: [conflict], truncated: false } });
    await mount(<SyncPanel target={{ document_id: "d1" }} scope="tenant" />);
    const text = host!.textContent ?? "";
    expect(text).toContain("Sync: conflicts (repo)");
    expect(text).toContain("main:docs/guide.md");
    expect(text).toContain("syncs on change");
    expect(text).toContain("1 open conflict");
    expect(text).toContain("run it here");
    expect(text).toContain("run it there");
  });

  it("shows nothing for a document that is not bound", async () => {
    const calls = stubDocument({ get_binding: { document_id: "d1", bound: false } });
    await mount(<SyncPanel target={{ document_id: "d1" }} scope="user" />);
    expect(host!.innerHTML).toBe("");
    expect(calls.map((c) => c.op)).toEqual(["get_binding"]);
  });

  it("previews with diff_remote and syncs in the chosen direction", async () => {
    const calls = stubDocument({
      get_binding: binding,
      list_conflicts: { conflicts: [], truncated: false },
      diff_remote: { dry_run: true, state: "local_ahead", outgoing: 2 },
      sync: { state: "in_sync", written: true, commit: "abc" },
    });
    await mount(<SyncPanel target={{ document_id: "d1" }} scope="tenant" />);
    const select = host!.querySelector("select")!;
    expect(select.value).toBe("both");
    act(() => {
      select.value = "push";
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await act(async () => button("Preview").click());
    await settle();
    expect(calls.find((c) => c.op === "diff_remote")).toMatchObject({ document_id: "d1", direction: "push", scope: "tenant" });
    expect(host!.textContent).toContain("outgoing: 2");
    await act(async () => button("Sync now").click());
    await settle();
    expect(calls.find((c) => c.op === "sync")).toMatchObject({ document_id: "d1", direction: "push" });
    expect(host!.textContent).toContain("commit: abc");
  });

  it("resolves a conflict with the side chosen", async () => {
    const calls = stubDocument({
      get_binding: binding,
      list_conflicts: { conflicts: [conflict], truncated: false },
      resolve_conflict: { resolved: true },
    });
    await mount(<SyncPanel target={{ document_id: "d1" }} scope="tenant" />);
    await act(async () => button("Take the remote's").click());
    await settle();
    expect(calls.find((c) => c.op === "resolve_conflict")).toMatchObject({ document_id: "d1", conflict_id: "c1", take: "remote" });
  });
});

describe("FolderSyncList", () => {
  it("gives each bound folder its panel, syncing by under_path", async () => {
    const calls = stubDocument({
      list_bindings: { bindings: [], folders: [{ under_path: "/kb/handbook", folder: true, bound: true }], truncated: false },
      get_binding: { ...binding, document_id: undefined, under_path: "/kb/handbook", folder: true },
    });
    await mount(<FolderSyncList scope="tenant" />);
    expect(host!.textContent).toContain("/kb/handbook");
    expect(calls.find((c) => c.op === "get_binding")).toMatchObject({ under_path: "/kb/handbook" });
    // A folder has no conflict list of its own: its documents' records are theirs.
    expect(calls.some((c) => c.op === "list_conflicts")).toBe(false);
  });
});

describe("syncReportLines", () => {
  it("names the numbers a person reads first and counts the lists", () => {
    expect(syncReportLines({ state: "in_sync", updated: 0, written: false, conflicts: [{}, {}], removed_here: [] })).toEqual([
      "state: in_sync",
      "written: false",
      "updated: 0",
      "conflicts: 2",
    ]);
  });
});
