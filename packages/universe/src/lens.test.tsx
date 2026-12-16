// @vitest-environment happy-dom
// The navigator's RFC HU P6 props: a lens map (asked for, its note on an empty
// map, its refusal), colour by group (a recolouring, never a reload) and the
// lasso (the documents of the stars drawn around). WebGL does not run under
// happy-dom, so the scene is a stand-in that records what it is told and
// reports fixed screen points.
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import UniverseNavigator from "./components/UniverseNavigator";
import type { UniverseDataLayer } from "./lib/dataLayer";
import type { GraphSnapshot, GraphSnapshotInput } from "./types";
import type { SceneGroups } from "./render/scene";

const scene = vi.hoisted(() => ({
  groups: [] as (SceneGroups | null)[],
  points: new Float32Array(0),
}));

vi.mock("./render/scene", () => ({
  UniverseScene: class {
    setText() {}
    refreshTheme() {}
    dispose() {}
    setAnimate() {}
    setData() {}
    setMode() {}
    setMarker() {}
    setSelection() {}
    setHits() {}
    flyTo() {}
    isInView() {
      return true;
    }
    home() {}
    frame() {}
    getCamera() {
      return undefined;
    }
    setCamera() {}
    setGroups(g: SceneGroups | null) {
      scene.groups.push(g);
    }
    screenPoints() {
      return scene.points;
    }
  },
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
beforeEach(() => {
  scene.groups = [];
  scene.points = new Float32Array(0);
});
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
});

async function settle(): Promise<void> {
  for (let i = 0; i < 5; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  }
}

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => {
    root!.render(node);
  });
  await settle();
  return host;
}

async function rerender(node: ReactNode): Promise<void> {
  await act(async () => {
    root!.render(node);
  });
  await settle();
}

// Documents A (A0, A1), B (B0, B1), C (C0); a lens map places each root.
function sky(projection?: GraphSnapshot["projection"]): GraphSnapshot {
  const ids = ["A0", "A1", "B0", "B1", "C0"];
  return {
    page: { documents: 3 },
    codes: { types: ["Plan"], statuses: ["draft"] },
    documents: {
      ids: ["A", "B", "C"],
      titles: ["Doc A", "Doc B", "Doc C"],
      root_chunk_ids: ["A0", "B0", "C0"],
      type_code: [0, 0, 0],
      status_code: [0, 0, 0],
    },
    chunks: {
      ids,
      document_idx: [0, 0, 1, 1, 2],
      parent_idx: [-1, 0, -1, 2, -1],
      type_code: ids.map(() => -1),
      status_code: ids.map(() => -1),
      titles: ids,
    },
    projection,
  };
}

const LENS_MAP: GraphSnapshot["projection"] = {
  model: "m",
  basis_version: 1,
  lens: "topics",
  lens_version: 2,
  xyz: [1, 2, 3, 0, 0, 0, 4, 5, 6, 0, 0, 0, 7, 8, 9],
  missing: [1, 3],
};

function data(snapshot: () => Promise<GraphSnapshot>): UniverseDataLayer & { graphSnapshot: ReturnType<typeof vi.fn> } {
  return {
    graphSnapshot: vi.fn(snapshot),
    search: vi.fn().mockResolvedValue({ hits: [] }),
  } as unknown as UniverseDataLayer & { graphSnapshot: ReturnType<typeof vi.fn> };
}

const firstInput = (d: { graphSnapshot: ReturnType<typeof vi.fn> }) => d.graphSnapshot.mock.calls[0][0] as GraphSnapshotInput;

describe("lens map", () => {
  it("TestNavigator_SendsTheLensInTheSnapshotRequest", async () => {
    const d = data(async () => sky(LENS_MAP));
    const el = await render(<UniverseNavigator dataLayer={d} scope="tenant" lens="topics" />);
    expect(firstInput(d).lens).toBe("topics");
    expect(firstInput(d).include).toContain("projection");
    expect(el.querySelector(".lu-lens")?.textContent).toBe("lens: topics");
    // A lens map opens in the meaning view.
    expect(el.querySelector(".lu-switch button:nth-child(2)")?.getAttribute("aria-pressed")).toBe("true");
  });

  it("TestNavigator_WithoutALensTheRequestIsUnchanged", async () => {
    const d = data(async () => sky());
    const el = await render(<UniverseNavigator dataLayer={d} scope="user" />);
    expect(firstInput(d)).toEqual({
      scope: "user",
      include: ["documents", "chunks", "edges", "dirents", "facts", "projection"],
      page_documents: 500,
      include_proposed: true,
      under_path: undefined,
      types: undefined,
      statuses: undefined,
      after: undefined,
    });
    expect("lens" in firstInput(d)).toBe(false);
    expect(el.querySelector(".lu-lens")).toBeNull();
    expect(el.querySelector(".lu-switch button:nth-child(1)")?.getAttribute("aria-pressed")).toBe("true");
  });

  it("TestNavigator_ChangingTheLensReloads", async () => {
    const d = data(async () => sky(LENS_MAP));
    await render(<UniverseNavigator dataLayer={d} scope="tenant" lens="topics" />);
    const before = d.graphSnapshot.mock.calls.length;
    await rerender(<UniverseNavigator dataLayer={d} scope="tenant" lens="purpose" />);
    expect(d.graphSnapshot.mock.calls.length).toBe(before + 1);
    expect((d.graphSnapshot.mock.calls.at(-1)![0] as GraphSnapshotInput).lens).toBe("purpose");
  });

  it("TestNavigator_AnEmptyLensMapShowsTheRuntimesNote", async () => {
    const note = "no map of this lens has been fitted yet; the projection sweeper fits it";
    const d = data(async () =>
      sky({ model: "m", basis_version: 0, lens: "topics", lens_version: 0, xyz: [], missing: [0, 1, 2, 3, 4], note }),
    );
    const el = await render(<UniverseNavigator dataLayer={d} scope="tenant" lens="topics" />);
    expect(el.querySelector(".lu-notice--lens")?.textContent).toBe(`No map of the lens topics yet: ${note}`);
    expect(el.querySelector(".lu-notice--error")).toBeNull();
  });

  it("TestNavigator_APlacedLensMapShowsNoNote", async () => {
    const d = data(async () => sky(LENS_MAP));
    const el = await render(<UniverseNavigator dataLayer={d} scope="tenant" lens="topics" />);
    expect(el.querySelector(".lu-notice--lens")).toBeNull();
  });

  it("TestNavigator_AnUnusableLensShowsItsReason", async () => {
    const d = data(async () => {
      throw new Error('400: {"error":"graph_snapshot: lens_unavailable: purpose (no basis fitted yet)"}');
    });
    const el = await render(<UniverseNavigator dataLayer={d} scope="tenant" lens="purpose" />);
    const notices = [...el.querySelectorAll(".lu-notice--error")].map((n) => n.textContent);
    expect(notices).toEqual(["This lens has no map to show: purpose (no basis fitted yet)"]);
  });

  it("TestNavigator_AnyOtherFailureStillReadsAsALoadFailure", async () => {
    const d = data(async () => {
      throw new Error("boom");
    });
    const el = await render(<UniverseNavigator dataLayer={d} scope="tenant" lens="topics" />);
    expect(el.querySelector(".lu-notice--error")?.textContent).toBe("Could not load the map: boom");
  });
});

describe("colour by group", () => {
  it("TestNavigator_ColourByReachesTheSceneAndNeverRefetches", async () => {
    const d = data(async () => sky());
    await render(<UniverseNavigator dataLayer={d} scope="user" colourBy={{ A: "x", B: "y" }} groupColours={{ x: "#ff0000" }} />);
    const loads = d.graphSnapshot.mock.calls.length;
    expect(scene.groups.at(-1)).toEqual({ colourBy: { A: "x", B: "y" }, groupColours: { x: "#ff0000" } });
    // The same groups in a fresh object: nothing to do.
    const told = scene.groups.length;
    await rerender(<UniverseNavigator dataLayer={d} scope="user" colourBy={{ A: "x", B: "y" }} groupColours={{ x: "#ff0000" }} />);
    expect(scene.groups.length).toBe(told);
    // New groups: recoloured, not reloaded.
    await rerender(<UniverseNavigator dataLayer={d} scope="user" colourBy={{ C: "z" }} />);
    expect(scene.groups.at(-1)).toEqual({ colourBy: { C: "z" }, groupColours: undefined });
    // Dropped: back to the colour scheme.
    await rerender(<UniverseNavigator dataLayer={d} scope="user" />);
    expect(scene.groups.at(-1)).toBeNull();
    expect(d.graphSnapshot.mock.calls.length).toBe(loads);
  });
});

describe("lasso", () => {
  const pointer = (type: string, x: number, y: number) =>
    new PointerEvent(type, { bubbles: true, clientX: x, clientY: y, pointerId: 1 });

  async function draw(el: HTMLElement, path: [number, number][]) {
    const svg = el.querySelector("svg.lu-lasso")!;
    await act(async () => {
      svg.dispatchEvent(pointer("pointerdown", ...path[0]));
      for (const p of path.slice(1)) svg.dispatchEvent(pointer("pointermove", ...p));
      svg.dispatchEvent(pointer("pointerup", ...path[path.length - 1]));
    });
    await settle();
  }

  it("TestNavigator_WithoutOnLassoThereIsNoLasso", async () => {
    const el = await render(<UniverseNavigator dataLayer={data(async () => sky())} scope="user" />);
    expect(el.querySelector(".lu-lasso-toggle")).toBeNull();
    expect(el.querySelector("svg.lu-lasso")).toBeNull();
  });

  it("TestNavigator_LassoReportsTheUniqueDocumentsDrawnAround", async () => {
    // Screen points per chunk A0 A1 B0 B1 C0: A0, A1 and B1 inside the square, B0 not drawn, C0 outside.
    scene.points = new Float32Array([10, 10, 20, 20, NaN, NaN, 30, 30, 200, 200]);
    const onLasso = vi.fn();
    const el = await render(<UniverseNavigator dataLayer={data(async () => sky())} scope="user" onLasso={onLasso} />);
    const toggle = el.querySelector<HTMLButtonElement>(".lu-lasso-toggle")!;
    expect(toggle.getAttribute("aria-pressed")).toBe("false");
    await act(async () => toggle.click());
    expect(toggle.getAttribute("aria-pressed")).toBe("true");
    expect(el.querySelector(".lu-hint")?.textContent).toBe("Draw around the stars to pick · Esc cancels");
    await draw(el, [
      [0, 0],
      [100, 0],
      [100, 100],
      [0, 100],
    ]);
    expect(onLasso).toHaveBeenCalledTimes(1);
    expect(onLasso).toHaveBeenCalledWith(["A", "B"]);
    // One lasso per arming.
    expect(el.querySelector("svg.lu-lasso")).toBeNull();
    expect(toggle.getAttribute("aria-pressed")).toBe("false");
  });

  it("TestNavigator_EscDisarmsTheLasso", async () => {
    const onLasso = vi.fn();
    const el = await render(<UniverseNavigator dataLayer={data(async () => sky())} scope="user" onLasso={onLasso} />);
    await act(async () => el.querySelector<HTMLButtonElement>(".lu-lasso-toggle")!.click());
    expect(el.querySelector("svg.lu-lasso")).not.toBeNull();
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
    });
    expect(el.querySelector("svg.lu-lasso")).toBeNull();
    expect(onLasso).not.toHaveBeenCalled();
  });
});
