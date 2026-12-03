import { describe, expect, it } from "vitest";
import type { OperatorTokenNameSummary } from "../api";
import { groupTokens, tokenKey } from "./TokenManager";

const t = (tenant_id: string, name: string, over: Partial<OperatorTokenNameSummary> = {}): OperatorTokenNameSummary => ({
  tenant_id,
  name,
  subject: `tok-${name}`,
  token_count: 1,
  has_current: true,
  last_updated: "",
  ...over,
});

describe("groupTokens", () => {
  const rows = [t("zeta", "b"), t("acme", "scrape"), t("acme", "api", { subject: "svc-billing" }), t("zeta", "api")];
  it("groups tokens under their tenant, tenants and names sorted", () => {
    const g = groupTokens(rows, "");
    expect(g.map((x) => x.tenant)).toEqual(["acme", "zeta"]);
    expect(g[0]!.rows.map((x) => x.name)).toEqual(["api", "scrape"]);
  });
  it("filters on the name, the tenant or the subject", () => {
    expect(groupTokens(rows, "BILLING").map((x) => x.rows.map(tokenKey))).toEqual([["acme/api"]]);
    expect(groupTokens(rows, "zeta").map((x) => x.tenant)).toEqual(["zeta"]);
  });
  it("keys a token on its tenant and name, since a name repeats across tenants", () => {
    expect(tokenKey(t("acme", "api"))).not.toBe(tokenKey(t("zeta", "api")));
  });
});
