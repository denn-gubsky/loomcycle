// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import Layout from "./Layout";
import { AppErrorBoundary } from "./ErrorBoundary";
import uk from "../i18n/locales/uk";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const SECRET = "lc_SECRETBEARER0001";
const boom = new Error(`request failed: Authorization: Bearer ${SECRET}`);

let root: Root | undefined;
let host: HTMLElement;
let logged: ReturnType<typeof vi.spyOn>;
let broken = true;

function Page() {
  if (broken) throw boom;
  return <p>the agents page</p>;
}

beforeEach(() => {
  broken = true;
  logged = vi.spyOn(console, "error").mockImplementation(() => {});
  // The shell's own reads; every other route is a 404.
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
      if (String(url).startsWith("/v1/_me")) {
        return json({ tenant_id: "acme", subject: "ops", scopes: ["substrate:admin"], is_admin: true, legacy: false });
      }
      if (String(url).startsWith("/v1/_users")) return json({ users: [] });
      return json({}, 404);
    }),
  );
});

afterEach(() => {
  act(() => root?.unmount());
  root = undefined;
  host.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  localStorage.clear();
});

async function render(node: ReactNode) {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(node));
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

const shell = (path: string) => (
  <MemoryRouter initialEntries={[path]}>
    <Routes>
      <Route path="/" element={<Layout />}>
        <Route path="agents" element={<Page />} />
        <Route path="run" element={<p>the run page</p>} />
      </Route>
    </Routes>
  </MemoryRouter>
);

const open = (href: string) =>
  act(async () => host.querySelector<HTMLAnchorElement>(`.sidebar a[href="${href}"]`)!.click());

describe("the error boundaries", () => {
  it("TestPageErrorBoundary_KeepsTheShellAndOpensAnotherPage", async () => {
    await render(shell("/agents"));
    const alert = host.querySelector('.content [role="alert"]')!;
    expect(alert.textContent).toContain("This page stopped working");
    expect(alert.querySelector("button")!.textContent).toBe("Reload");

    await open("/run");
    expect(host.querySelector(".content")!.textContent).toBe("the run page");
  });

  it("TestPageErrorBoundary_OpeningThePageAgainTriesItAgain", async () => {
    await render(shell("/run"));
    await open("/agents");
    expect(host.querySelector('.content [role="alert"]')).not.toBeNull();

    broken = false;
    await open("/agents");
    expect(host.querySelector(".content")!.textContent).toBe("the agents page");
  });

  it("TestPageErrorBoundary_LogsTheErrorAndKeepsItOffThePage", async () => {
    await render(shell("/agents"));
    expect(host.innerHTML).not.toContain(SECRET);
    expect(logged.mock.calls.some((args: unknown[]) => args[0] === "loomcycle: the page could not be rendered" && args[1] === boom)).toBe(true);
  });

  it("TestAppErrorBoundary_ShowsTheNoticeInTheReadersLanguageAndReloads", async () => {
    await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <AppErrorBoundary>
          <Page />
        </AppErrorBoundary>
      </LoomcycleI18nProvider>,
    );
    expect(host.querySelector('[role="alert"]')!.textContent).toContain("Застосунок перестав працювати");
    const reload = vi.spyOn(window.location, "reload").mockImplementation(() => {});
    await act(async () => host.querySelector("button")!.click());
    expect(reload).toHaveBeenCalledOnce();
  });
});
