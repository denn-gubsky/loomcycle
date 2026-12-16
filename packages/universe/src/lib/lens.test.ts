import { describe, expect, it } from "vitest";
import { addPage, emptyModel, modelToPage } from "./model";
import { projectionFrame } from "./projection";
import { chunkRgb } from "./colors";
import { groupColouring, groupHex, groupRgb } from "./groups";
import { inPolygon, lassoDocuments, starsInLasso, type LassoPoint } from "./lasso";
import type { GraphSnapshot } from "../types";

// Documents A (A0 root, A1), B (B0, B1), C (C0). A lens map (RFC HU P6) gives
// each document one triple, at its root chunk's position; every other chunk is
// missing (and zeroed in xyz, as the runtime sends it).
function lensPage(over: Partial<NonNullable<GraphSnapshot["projection"]>> = {}): GraphSnapshot {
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
    projection: {
      model: "openai/text-embedding-3-small",
      basis_version: 2,
      method: "pca",
      lens: "topics",
      lens_version: 4,
      xyz: [1, 2, 3, 0, 0, 0, -4, 5, 6, 0, 0, 0, 7, -8, 9],
      missing: [1, 3],
      ...over,
    },
  };
}

describe("lens map fold", () => {
  it("TestLensMap_EachDocumentTakesItsRootsPoint", () => {
    const m = emptyModel();
    addPage(m, lensPage());
    const at = (id: string) => {
      const c = m.chunkIndex.get(id)!;
      return m.chunk.proj.slice(c * 3, c * 3 + 3);
    };
    expect(at("A0")).toEqual([1, 2, 3]);
    expect(at("B0")).toEqual([-4, 5, 6]);
    expect(at("C0")).toEqual([7, -8, 9]);
    expect(at("A1").every(Number.isNaN)).toBe(true);
    expect(at("B1").every(Number.isNaN)).toBe(true);
    expect(m.projection).toMatchObject({ placed: 3, basisVersion: 2, lens: "topics", mixedBasis: false });
  });

  it("TestLensMap_AnUnplacedChunkSitsBesideItsRoot", () => {
    const m = emptyModel();
    addPage(m, lensPage());
    const f = projectionFrame(m, false);
    for (const [chunk, root] of [
      ["A1", "A0"],
      ["B1", "B0"],
    ]) {
      const c = m.chunkIndex.get(chunk)!;
      const r = m.chunkIndex.get(root)!;
      expect(f.placed[c]).toBe(1);
      const d = Math.hypot(f.pos[c * 3] - f.pos[r * 3], f.pos[c * 3 + 1] - f.pos[r * 3 + 1], f.pos[c * 3 + 2] - f.pos[r * 3 + 2]);
      expect(d).toBeLessThanOrEqual(1.4 + 1e-6);
    }
  });

  it("TestLensMap_AnEmptyMapPlacesNothingAndKeepsTheNote", () => {
    const m = emptyModel();
    addPage(m, lensPage({ basis_version: 0, xyz: [], missing: [0, 1, 2, 3, 4], note: "no map of this lens has been fitted yet" }));
    expect(m.projection.placed).toBe(0);
    expect(m.projection.note).toBe("no map of this lens has been fitted yet");
    expect(m.projection.lens).toBe("topics");
  });

  it("TestLensMap_ASplicedPageKeepsTheLens", () => {
    const m = emptyModel();
    addPage(m, lensPage());
    const back = emptyModel();
    addPage(back, modelToPage(m, () => true));
    expect(back.projection).toMatchObject({ placed: 3, lens: "topics" });
  });

  it("TestChunkMap_LeavesLensAndNoteUnset", () => {
    const m = emptyModel();
    const p = lensPage();
    delete p.projection!.lens;
    delete p.projection!.lens_version;
    addPage(m, p);
    expect("lens" in m.projection).toBe(false);
    expect("note" in m.projection).toBe(false);
  });
});

describe("colour by group", () => {
  const model = () => {
    const m = emptyModel();
    addPage(m, lensPage());
    return m;
  };

  it("TestGroupColouring_GroupedDocumentsWearTheirGroupsColour", () => {
    const m = model();
    const g = groupColouring(m, { A: "x", B: "y" }, { x: "#ff0000" });
    expect(g.rgb(m.chunkIndex.get("A0")!)).toEqual([1, 0, 0]);
    // No colour given for y: the stable one by key.
    expect(g.rgb(m.chunkIndex.get("B0")!)).toEqual(groupRgb("y"));
    // A chunk is its document's group colour, lightened.
    const a1 = g.rgb(m.chunkIndex.get("A1")!);
    expect(a1[0]).toBe(1);
    expect(a1[1]).toBeGreaterThan(0);
    expect(a1[1]).toBe(a1[2]);
  });

  it("TestGroupColouring_UngroupedDocumentsAreMutedAndKeepTheirColour", () => {
    const m = model();
    const g = groupColouring(m, { A: "x", B: "y" });
    const c0 = m.chunkIndex.get("C0")!;
    expect(g.muted(c0)).toBe(true);
    expect(g.rgb(c0)).toEqual(chunkRgb(m, c0));
    for (const id of ["A0", "A1", "B0", "B1"]) expect(g.muted(m.chunkIndex.get(id)!)).toBe(false);
  });

  it("TestGroupColouring_AnEmptyGroupKeyIsNoGroup", () => {
    const m = model();
    const g = groupColouring(m, { A: "" });
    expect(g.muted(m.chunkIndex.get("A0")!)).toBe(true);
  });

  it("TestGroupHex_IsStableByKey", () => {
    expect(groupHex("cluster-3")).toBe(groupHex("cluster-3"));
    expect(groupHex("cluster-3")).toMatch(/^#[0-9a-f]{6}$/);
    expect(groupHex("cluster-3")).not.toBe(groupHex("cluster-4"));
  });
});

describe("lasso", () => {
  const square: LassoPoint[] = [
    [0, 0],
    [10, 0],
    [10, 10],
    [0, 10],
  ];

  it("TestInPolygon_EvenOddRule", () => {
    expect(inPolygon(5, 5, square)).toBe(true);
    expect(inPolygon(15, 5, square)).toBe(false);
    expect(inPolygon(-1, 5, square)).toBe(false);
    // A concave shape: the notch of a U is outside.
    const u: LassoPoint[] = [
      [0, 0],
      [9, 0],
      [9, 9],
      [6, 9],
      [6, 3],
      [3, 3],
      [3, 9],
      [0, 9],
    ];
    expect(inPolygon(4.5, 6, u)).toBe(false);
    expect(inPolygon(1.5, 6, u)).toBe(true);
    expect(inPolygon(4.5, 1.5, u)).toBe(true);
  });

  it("TestInPolygon_FewerThanThreeVerticesEncloseNothing", () => {
    expect(inPolygon(0, 0, [])).toBe(false);
    expect(inPolygon(1, 1, [[0, 0], [2, 2]])).toBe(false);
    expect(starsInLasso([1, 1], [[0, 0], [2, 2]])).toEqual([]);
  });

  it("TestStarsInLasso_PicksTheDrawnPointsInsideOnly", () => {
    // Star 0 inside, 1 outside, 2 not drawn (NaN), 3 inside, 4 outside but in the bounding box of a triangle.
    const tri: LassoPoint[] = [
      [0, 0],
      [10, 0],
      [0, 10],
    ];
    const xy = [1, 1, 20, 20, NaN, NaN, 4, 4, 9, 9];
    expect(starsInLasso(xy, tri)).toEqual([0, 3]);
    expect(starsInLasso(new Float32Array(xy), tri)).toEqual([0, 3]);
  });

  it("TestLassoDocuments_EachDocumentOnceInOrderFirstMet", () => {
    const m = emptyModel();
    addPage(m, lensPage());
    const ix = (id: string) => m.chunkIndex.get(id)!;
    // Two chunks of B, then A's root and chunk; a formation star past the chunks names none.
    expect(lassoDocuments(m, [ix("B1"), ix("B0"), ix("A1"), ix("A0"), m.chunkCount + 1])).toEqual(["B", "A"]);
    expect(lassoDocuments(m, [])).toEqual([]);
  });
});
