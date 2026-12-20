import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { MyTenant } from "../api";
import { GuestTenantSelect, TenantRefusedNotice } from "./GuestTenantMenu";

const home: MyTenant = { tenant_id: "acme", home: true, subject: "ann", groups: [] };
const cust: MyTenant = { tenant_id: "cust", home: false, subject: "guest:acme:ann", groups: [] };

const select = (tenants: MyTenant[], failed = false) =>
  renderToStaticMarkup(
    createElement(GuestTenantSelect, { tenants, current: "cust", failed, busy: false, onPick: () => {} }),
  );

describe("GuestTenantSelect", () => {
  it("offers nothing to a person with one tenant", () => {
    expect(select([])).toBe("");
    expect(select([home])).toBe("");
  });

  it("lists the tenants, marks which is the person's own, and selects the current one", () => {
    const html = select([home, cust]);
    expect(html).toContain(">acme (yours)</option>");
    expect(html).toMatch(/<option value="cust" selected="">cust \(guest\)<\/option>/);
    expect(html).not.toContain('role="alert"');
  });

  it("says when the switch failed", () => {
    expect(select([home, cust], true)).toContain('role="alert"');
  });
});

describe("TenantRefusedNotice", () => {
  const notice = (refusal: Parameters<typeof TenantRefusedNotice>[0]["refusal"]) =>
    renderToStaticMarkup(createElement(TenantRefusedNotice, { refusal, onAct: () => {} }));

  it("is absent while the page is served", () => {
    expect(notice(null)).toBe("");
  });

  it("offers the way out that fits the reason", () => {
    expect(notice("guest_access_ended")).toContain("Go to your own tenant");
    expect(notice("tenant_switched")).toContain("Reload");
  });
});
