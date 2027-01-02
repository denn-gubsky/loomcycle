import { describe, expect, it } from "vitest";
import type { TokenLimit } from "../../api";
import { ceilingText, filterWalkGroups, groupLimits, limitKey, limitLabel, limitState, parseMaxRunning, usedShare, walkGroupKey } from "./model";

const l = (over: Partial<TokenLimit>): TokenLimit => ({
  scope: "tenant",
  tenant_id: "acme",
  scope_id: "",
  soft_limit: null,
  hard_limit: null,
  used: 0,
  ...over,
});

describe("limitState", () => {
  it("is over hard at or past the hard ceiling, over soft at or past the soft one", () => {
    expect(limitState(l({ used: 100, soft_limit: 50, hard_limit: 100 }))).toBe("hard");
    expect(limitState(l({ used: 60, soft_limit: 50, hard_limit: 100 }))).toBe("soft");
    expect(limitState(l({ used: 10, soft_limit: 50, hard_limit: 100 }))).toBe("ok");
    expect(limitState(l({ used: 10 }))).toBe("none");
  });
});

describe("usedShare", () => {
  it("measures use against the hard ceiling, else the soft one, clamped", () => {
    expect(usedShare(l({ used: 25, soft_limit: 50, hard_limit: 100 }))).toBe(0.25);
    expect(usedShare(l({ used: 25, soft_limit: 50 }))).toBe(0.5);
    expect(usedShare(l({ used: 500, hard_limit: 100 }))).toBe(1);
    expect(usedShare(l({ used: 5 }))).toBeNull();
  });
});

describe("grouping and labels", () => {
  const rows = [
    l({ scope: "user", tenant_id: "acme", scope_id: "bob" }),
    l({ scope: "operator", tenant_id: "", scope_id: "" }),
    l({ tenant_id: "zeta" }),
    l({ tenant_id: "acme" }),
    l({ scope: "user", tenant_id: "zeta", scope_id: "bob" }),
  ];
  it("sorts budgets into scopes, by label then tenant, with a key that tells same-named users apart", () => {
    const g = groupLimits(rows, "");
    expect(g.operator.map(limitLabel)).toEqual(["every tenant"]);
    expect(g.tenant.map(limitLabel)).toEqual(["acme", "zeta"]);
    expect(g.user.map((r) => r.tenant_id)).toEqual(["acme", "zeta"]);
    expect(limitKey(g.user[0]!)).not.toBe(limitKey(g.user[1]!));
  });
  it("filters on the tenant or the user", () => {
    const g = groupLimits(rows, "ZETA");
    expect(g.tenant.map(limitLabel)).toEqual(["zeta"]);
    expect(g.user.map((r) => r.tenant_id)).toEqual(["zeta"]);
    expect(g.operator).toEqual([]);
  });
});

describe("ceilingText", () => {
  it("shows an exact shorthand, else the number, and nothing for unlimited", () => {
    expect(ceilingText(100_000_000)).toBe("100M");
    expect(ceilingText(500_000)).toBe("500K");
    expect(ceilingText(2_000_000_000)).toBe("2G");
    expect(ceilingText(1_500_001)).toBe("1500001");
    expect(ceilingText(null)).toBe("");
  });
});

describe("walk groups", () => {
  const g = (name: string, tenant = "acme") => ({ tenant, name, max_running: 2, running: 0, queued: 0 });

  it("filters by name or tenant and sorts by name", () => {
    const all = [g("qa"), g("dev", "globex"), g("dev")];
    expect(filterWalkGroups(all, "").map(walkGroupKey)).toEqual(["acme|dev", "globex|dev", "acme|qa"]);
    expect(filterWalkGroups(all, " GLOB").map(walkGroupKey)).toEqual(["globex|dev"]);
    expect(filterWalkGroups(all, "q").map(walkGroupKey)).toEqual(["acme|qa"]);
  });

  it("reads a whole number from 1 to 1000", () => {
    expect([" 1 ", "1000"].map(parseMaxRunning)).toEqual([1, 1000]);
    for (const bad of ["", "0", "1001", "2.5", "-1", "1e2", "two"]) expect(parseMaxRunning(bad)).toBeUndefined();
  });
});
