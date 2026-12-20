// The tenant this page works in (RFC IP P4).
//
// A person whom another tenant admitted as a guest can enter it from the top
// bar. The choice is one cookie for the whole browser, so a tab left open in
// one tenant would act in the one another tab entered. Each request therefore
// names the tenant the page was loaded in, and the server refuses a mismatch.
//
// A refusal is shown as a banner with a button (TenantRefusedBanner), never
// followed by an automatic reload: a background poll would otherwise throw
// away text typed into a page nobody was looking at.

export const UI_TENANT_HEADER = "X-Loomcycle-Tenant";
export const UI_TENANT_REFUSED_HEADER = "X-Loomcycle-Tenant-Refused";

/** Why the server stopped serving this page: the guest membership is over, or
 *  another tab changed the tenant. */
export type TenantRefusal = "guest_access_ended" | "tenant_switched";

let pageTenant = "";
let refusal: TenantRefusal | null = null;
// Set while the page itself switches: its own polls are refused in the moment
// before it goes, which is no news.
let leaving = false;
const listeners = new Set<() => void>();

export function setPageTenant(tenant: string): void {
  pageTenant = tenant;
}

export function getPageTenant(): string {
  return pageTenant;
}

export function getTenantRefusal(): TenantRefusal | null {
  return refusal;
}

export function onTenantRefusal(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/** Notes a response's refusal, when it is one. The first reason stays: once the
 *  page is refused, every later request only repeats it. */
export function noteTenantRefusal(resp: Response): void {
  const why = resp.headers.get(UI_TENANT_REFUSED_HEADER);
  if (leaving || refusal !== null) return;
  if (why !== "guest_access_ended" && why !== "tenant_switched") return;
  refusal = why;
  listeners.forEach((l) => l());
}

/** Enters a tenant, then loads the UI afresh: everything on the page belongs
 *  to the tenant it leaves. Throws when the server refuses. */
export async function switchTenant(
  enter: () => Promise<unknown>,
  go: (url: string) => void = (url) => window.location.assign(url),
): Promise<void> {
  leaving = true;
  try {
    await enter();
  } catch (e) {
    leaving = false;
    throw e;
  }
  go("/ui/");
}

/** Back to how a fresh page starts, for tests. */
export function resetUITenant(): void {
  pageTenant = "";
  refusal = null;
  leaving = false;
}
