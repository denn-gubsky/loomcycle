import { describe, expect, it } from "vitest";
import { distinctScopeIds, movable, selectionOf, sharedScopeId } from "./model";

const report = {
  orphaned: 37,
  collisions: 2,
  skipped_global: 3,
  applied: false,
  moved: 0,
  groups: [
    { scope: "user", scope_id: "u-42", rows: 20, collisions: 0 },
    { scope: "user", scope_id: "u-77", rows: 15, collisions: 2 },
    { scope: "agent", scope_id: "u-42", rows: 2, collisions: 0 },
  ],
};

describe("selectionOf", () => {
  it("covers every stranded row with no narrowing", () => {
    expect(selectionOf(report, { kind: "all" })).toEqual({ rows: 37, collisions: 2, alsoMoves: [] });
  });
  it("narrows a group to its scope_id and takes along the groups that share it", () => {
    const s = selectionOf(report, { kind: "group", scope: "user", scopeId: "u-42" })!;
    expect(s.scopeIds).toEqual(["u-42"]);
    expect(s.rows).toBe(22);
    expect(s.alsoMoves.map((g) => g.scope)).toEqual(["agent"]);
    expect(selectionOf(report, { kind: "group", scope: "user", scopeId: "u-77" })).toEqual({
      rows: 15,
      collisions: 2,
      scopeIds: ["u-77"],
      alsoMoves: [],
    });
  });
  it("has nothing to say about a group that is gone", () => {
    expect(selectionOf(report, { kind: "group", scope: "user", scopeId: "u-1" })).toBeNull();
  });
});

describe("movable / sharedScopeId / distinctScopeIds", () => {
  it("never counts a collision as movable", () => {
    expect(movable(15, 2)).toBe(13);
    expect(movable(2, 5)).toBe(0);
  });
  it("finds the other scopes of a scope_id and counts distinct ids", () => {
    expect(sharedScopeId(report.groups, report.groups[1]!)).toEqual([]);
    expect(distinctScopeIds(report.groups)).toBe(2);
  });
});
