import { beforeEach, describe, expect, it } from "vitest";
import { withUIHeader } from "./uiSession";
import {
  UI_TENANT_HEADER,
  UI_TENANT_REFUSED_HEADER,
  getTenantRefusal,
  onTenantRefusal,
  resetUITenant,
  setPageTenant,
  switchTenant,
} from "./uiTenant";

const origin = "http://loomcycle.test:8787";

// A server that refuses with `why` (none: 204), recording the tenant header.
function server(why = "") {
  const tenants: (string | null)[] = [];
  const impl = (async (_: RequestInfo | URL, init?: RequestInit) => {
    tenants.push(new Headers(init?.headers).get(UI_TENANT_HEADER));
    return why
      ? new Response("{}", { status: 403, headers: { [UI_TENANT_REFUSED_HEADER]: why } })
      : new Response(null, { status: 204 });
  }) as unknown as typeof fetch;
  return { tenants, f: withUIHeader(impl, origin) };
}

beforeEach(resetUITenant);

describe("the page's tenant", () => {
  it("is sent with same-origin requests once known", async () => {
    const { tenants, f } = server();
    await f("/v1/_me");
    setPageTenant("cust");
    await f("/v1/runs");
    await f("https://elsewhere.example/x");
    expect(tenants).toEqual([null, "cust", null]);
  });

  it("reports the first refusal, and once", async () => {
    let told = 0;
    const off = onTenantRefusal(() => told++);
    await server("tenant_switched").f("/v1/runs");
    await server("guest_access_ended").f("/v1/runs");
    off();
    expect(getTenantRefusal()).toBe("tenant_switched");
    expect(told).toBe(1);
  });

  it("ignores a reason it does not know, and any other site's answer", async () => {
    await server("something_new").f("/v1/runs");
    await server("tenant_switched").f("https://elsewhere.example/x");
    expect(getTenantRefusal()).toBeNull();
  });
});

describe("switchTenant", () => {
  it("loads the UI afresh, and its own last requests are no news", async () => {
    const went: string[] = [];
    await switchTenant(async () => {}, (u) => went.push(u));
    await server("tenant_switched").f("/v1/runs");
    expect(went).toEqual(["/ui/"]);
    expect(getTenantRefusal()).toBeNull();
  });

  it("stays on the page when the server refuses", async () => {
    const went: string[] = [];
    await expect(
      switchTenant(
        async () => {
          throw new Error("no");
        },
        (u) => went.push(u),
      ),
    ).rejects.toThrow("no");
    expect(went).toEqual([]);
    await server("tenant_switched").f("/v1/runs");
    expect(getTenantRefusal()).toBe("tenant_switched");
  });
});
