// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, PSEUDO_LOCALE, pseudoBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import UsageDashboard from "../pages/usage/UsageDashboard";
import LimitsView from "../pages/LimitsView";
import RoutingView from "../pages/RoutingView";
import ActivityMonitor from "../pages/ActivityMonitor";
import MetricsDisabledEmpty from "../components/activity/MetricsDisabledEmpty";
import { DEFAULT_METRICS_DISABLED_HINT } from "../api";

// The cost & models area (RFC HQ P8d) in the pseudo-locale: every catalog string
// comes out accented, so a plain English word left on a page is a literal the
// translation missed. Each page is mounted against a stubbed server returning
// representative data, so the populated views render, not only the empty ones.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

// recharts measures its container; happy-dom has no ResizeObserver.
class RO {
  observe() {}
  unobserve() {}
  disconnect() {}
}

// Text the check may meet that is not the page's own words.
const ALLOW: (string | RegExp)[] = [
  // An entry's path in the configuration document.
  /\btiers\.high\b/,
  // The shared console parts (components/console/parts.tsx) wrap the label this
  // area passes in their own English; that file belongs to another area.
  "Collapse the",
  "Show the",
  "Breadcrumb",
  // Data the stub returned: user, tenant, provider and model ids, the tier
  // names from config, a currency code, an auth kind, an error from the server.
  /\bu-[0-9]\b/,
  /\bacme\b/,
  /\bUSD\b/,
  /\banthropic\b/,
  /\bollama\b/,
  /\bopenai\b/,
  /\bbrave\b/,
  /claude-[a-z0-9-]+/,
  /nomic-embed-text/,
  /\b(low|middle|high|pro)\b/,
  /\bapi_key\b/,
  "connection refused",
  "timeout",
  "deepseek-chat",
  "qwen3",
  "fast",
  // Wire values shown as data: a model's kind, a call's class.
  /\bembedder\b/,
  /\b(foreground|background)\b/,
  // The shared tree row (components/console/parts.tsx) labels its toggle in
  // English; that file belongs to another area.
  /^(expand|collapse)$/,
  // What the formatters write: the pseudo-locale formats as English, so units,
  // month names, AM/PM and Intl's relative "now" are formatter output, not
  // catalog text (a real locale writes its own).
  /\b\d[\d.,]* (MB|GB)\b/,
  /\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\b/,
  /\b[AP]M\b/,
  /\bnow\b/,
  // Product and standard names kept in English by the glossary.
  "UTC",
  "CPU",
  "CSV",
  "loomcycle",
  // The token shorthand the limits editor accepts (K/M/G), identifiers.
  /\b[0-9.,]+[KMGT]\b/,
];

let root: Root | undefined;
let host: HTMLElement | undefined;

beforeEach(() => {
  localStorage.clear();
  vi.stubGlobal("ResizeObserver", RO);
});
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 10; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function render(node: ReactNode, at = "/", path = "/"): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () =>
    root!.render(
      <MemoryRouter initialEntries={[at]}>
        <Routes>
          <Route element={<Outlet context={{ principal: null, focusTenant: "" }} />}>
            <Route path={path} element={node} />
          </Route>
        </Routes>
      </MemoryRouter>,
    ),
  );
  await settle();
  return host;
}

const pseudo = (node: ReactNode) => (
  <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
    {node}
  </LoomcycleI18nProvider>
);

const MB = 1024 * 1024;
const now = Date.now();
const at = (secAgo: number) => new Date(now - secAgo * 1000).toISOString();

function agg(extra: Record<string, unknown>, cost: number) {
  return {
    input_tokens: 1200,
    output_tokens: 300,
    cache_creation_tokens: 0,
    cache_read_tokens: 40,
    cost,
    currency: "USD",
    call_count: 4,
    unpriced_calls: 1,
    audio_seconds: 90,
    input_chars: 500,
    pieces: 3,
    ...extra,
  };
}

function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url.startsWith("/v1/_usage/speed")) {
        return json({
          models: [{ model: "claude-sonnet-5-5", calls: 9, duration_p50_ms: 2500, duration_p95_ms: 42000, ttft_p50_ms: 340, output_tokens_per_s: 61.4 }],
        });
      }
      if (url.startsWith("/v1/_usage/media")) return json({ tenant_id: "acme", enabled: true, used_bytes: 12 * MB, limit_bytes: 2048 * MB });
      if (url.startsWith("/v1/_usage?")) {
        const q = new URLSearchParams(url.slice(url.indexOf("?") + 1));
        const group = q.get("group_by") ?? "";
        const period = q.get("bucket") ? { period: "2026-12-01T00:00:00Z" } : {};
        const rows = group.includes("user")
          ? [agg({ user_id: "u-1", tenant_id: "acme", ...period }, 0.3), agg({ user_id: "", tenant_id: "", ...period }, 0.1)]
          : group.includes("model")
            ? [agg({ model: "claude-sonnet-5-5", ...period }, 0.5), agg({ model: "", ...period }, 0.05)]
            : [
                agg({ provider: "anthropic", class: "foreground", credential_source: "operator", tier: "high", tenant_id: "acme", ...period }, 0.6),
                agg({ provider: "ollama", class: "background", credential_source: "tenant", tier: "", tenant_id: "", ...period }, 0.2),
              ];
        return json({ group_by: group.split(","), rows, detail_since: "2026-11-01T00:00:00Z" });
      }
      if (url.startsWith("/v1/_limits")) {
        return json({
          limits: [
            { tenant_id: "acme", scope: "tenant", scope_id: "", soft_limit: 1_000_000, hard_limit: 5_000_000, used: 4_200_000, updated_at: at(3600), updated_by: "ops" },
            { tenant_id: "acme", scope: "user", scope_id: "u-1", soft_limit: 100_000, used: 150_000 },
            { tenant_id: "", scope: "operator", scope_id: "", hard_limit: 50_000_000, used: 1_000 },
          ],
        });
      }
      if (url.startsWith("/v1/_walk_groups")) {
        return json({
          groups: [
            { tenant: "acme", name: "fast", max_running: 2, running: 2, queued: 3, updated_at: at(3600), updated_by: "u-1" },
          ],
        });
      }
      if (url.startsWith("/v1/_users")) return json({ users: [] });
      if (url.startsWith("/v1/_tenants")) return json({ tenants: [{ tenant: "acme", runs: 2 }] });
      if (url.startsWith("/v1/_routing")) {
        return json({
          generated_at: at(5),
          operator_key_restricted: true,
          user_tiers: [
            {
              name: "",
              tiers: [
                {
                  tier: "high",
                  cascade: [
                    { provider: "anthropic", model: "claude-sonnet-5-5", primary: true, available: true, selected: true },
                    { provider: "openai", model: "fast", primary: false, available: false, reachable: false },
                  ],
                },
                { tier: "low", cascade: [] },
              ],
            },
            { name: "pro", tiers: [{ tier: "middle", cascade: [{ provider: "ollama", model: "qwen3", primary: true, available: false, rate_limited: true }] }] },
          ],
          providers: [
            { provider: "anthropic", reachable: true, excluded: false, auth: "api_key" },
            { provider: "openai", reachable: false, excluded: true, last_error: "connection refused" },
          ],
          search: [{ provider: "brave", primary: true, available: false, selected: false, last_error: "connection refused" }],
          embedder: { provider: "ollama", model: "nomic-embed-text", alias: "embed", state: "failing", calls: 10, failures: 2, last_failure_kind: "timeout", dimension: 768 },
          decision: { models: [{ name: "fast", provider: "openai", model: "deepseek-chat", default: true, reachable: true, listed: false, available: false }] },
          media: { profiles: [{ name: "fast", makes: "picture", default: true, provider: "openai", model: "deepseek-chat", reachable: true, listed: false }] },
        });
      }
      if (url === "/healthz") return json({ ok: true, metrics_enabled: true });
      if (url.startsWith("/v1/_metrics/samples")) {
        const s = (ago: number, queued: number) => ({
          sampled_at: at(ago),
          active_runs: 2,
          queued_runs: queued,
          loomcycle_rss_bytes: 64 * MB,
          loomcycle_heap_alloc_bytes: 10 * MB,
          loomcycle_heap_inuse_bytes: 12 * MB,
          loomcycle_num_goroutines: 118,
          loomcycle_cpu_pct_x100: 300,
          system_cpu_pct_x100: 2000,
          system_mem_used_mb: 4096,
          system_mem_available_mb: 2048,
        });
        return json({ samples: [s(10, 0), s(5, 3)] });
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

// Clicks the tree row whose name is `name` (pseudo-accented or not).
async function select(el: HTMLElement, match: (name: string) => boolean) {
  const n = [...el.querySelectorAll("[role=tree] .etree-name")].find((x) => match(x.textContent ?? ""));
  if (!n) throw new Error(`no matching row in: ${el.textContent}`);
  await act(async () => (n.closest(".etree-row") as HTMLElement).click());
  await settle();
}

describe("cost & models in the pseudo-locale", () => {
  it("TestCost_UsageOverviewHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(pseudo(<UsageDashboard />), "/usage/overview?compare=1&tenant=acme", "/usage/:tab?");
    expect(el.querySelector(".usage-table tbody tr")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestCost_UsageModelsReportAndRowHaveNoUntranslatedText", async () => {
    stubServer();
    const el = await render(pseudo(<UsageDashboard />), "/usage/models", "/usage/:tab?");
    expect(el.querySelectorAll(".usage-table thead th").length).toBeGreaterThan(10); // the speed columns
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await act(async () => root!.unmount());
    root = undefined;
    host!.remove();
    const item = await render(pseudo(<UsageDashboard />), "/usage/models?item=claude-sonnet-5-5", "/usage/:tab?");
    expect(item.querySelector(".console-meta-grid")).not.toBeNull();
    expect(findUntranslatedText(item, { allow: ALLOW })).toEqual([]);
  });

  it("TestCost_UsageUsersReportWithBudgetsHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(pseudo(<UsageDashboard />), "/usage/users?tenant=acme&provider=anthropic", "/usage/:tab?");
    expect(el.querySelector(".usage-budget")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestCost_LimitsHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(pseudo(<LimitsView />));
    expect(el.querySelector(".console-meta-grid")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // The add form, and a soft-only user budget.
    const add = el.querySelector<HTMLButtonElement>(".console-toolbar .console-primary");
    await act(async () => add!.click());
    await settle();
    expect(el.querySelector("form")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await select(el, (n) => n === "u-1");
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // A walk group, and its form.
    await select(el, (n) => n === "fast");
    expect(el.querySelector('input[type="number"]')).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await act(async () => add!.click());
    await settle();
    expect(el.querySelector('form input[type="number"]')).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestCost_RoutingHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(pseudo(<RoutingView />));
    expect(el.querySelector(".routing-tier-card")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // A tier's cascade, a provider, and each service card.
    await select(el, (n) => n === "high");
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    for (const leaf of ["openai", "anthropic"]) {
      await select(el, (n) => n === leaf);
      expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    }
    const leaves = [...el.querySelectorAll("[role=tree] .etree-name")].map((n) => n.textContent ?? "");
    for (const name of leaves.slice(-4)) {
      await select(el, (n) => n === name);
      expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    }
  });

  it("TestCost_RoutingEditorHasNoUntranslatedText", async () => {
    stubServer();
    const base = globalThis.fetch;
    const view = {
      models: {
        fast: { provider: "anthropic", model: "claude-sonnet-5-5", source: "yaml" },
        qwen3: { provider: "ollama", model: "qwen3", kind: "embedder", source: "deployment" },
      },
      tiers: { high: { candidates: [{ alias: "fast", provider: "anthropic", model: "claude-sonnet-5-5" }, { provider: "ollama", model: "qwen3" }, { alias: "acme" }], list_order: true, source: "tenant" }, low: { candidates: [{ alias: "fast", provider: "anthropic", model: "claude-sonnet-5-5" }], list_order: false, source: "yaml" } },
      user_tiers: { pro: { tiers: {}, fallback_on_error: true, provider_priority: ["anthropic"], source: "tenant" } },
      provider_priority: ["anthropic", "ollama"],
      provider_priority_source: "yaml",
      defaults: { provider: "anthropic", model: "claude-sonnet-5-5", source: "yaml" },
      pricing: { currency: "USD", models: { "anthropic/claude-sonnet-5-5": { input: 3, output: 15, source: "yaml" } } },
    };
    const config = {
      scope: "tenant",
      tenant: "acme",
      revision: 3,
      updated_at: at(60),
      updated_by: "u-1",
      layer: { tiers: { high: ["fast", { provider: "ollama", model: "qwen3" }, "acme"] }, user_tiers: { pro: {} }, provider_priority: ["anthropic", "ollama"], hide: { models: ["qwen3"] } },
      inherited: view,
      effective: view,
      can_edit: true,
      policy: { self_service: true, providers: ["*"], models: ["*"], own_providers: false, operator_key: "allow" },
      stored_policy: { self_service: true },
      providers: [
        { id: "anthropic", driver: "anthropic", key: "tenant", key_name: "acme", reachable: true },
        { id: "ollama", driver: "ollama", key: "none", reachable: false },
        { id: "openai", driver: "openai", key: "missing", refused: "timeout" },
      ],
      agents: [{ name: "u-1", tier: "high", provider: "anthropic", model: "claude-sonnet-5-5" }, { name: "u-2", fixed: true, provider: "ollama", model: "qwen3" }],
      agents_truncated: true,
      moves: [{ from: "ollama", to: "anthropic", agents: ["u-1"] }, { from: "ollama", reason: "timeout", agents: ["u-2"] }],
      warnings: [],
      changed: true,
      revisions: [{ revision: 2, action: "update", created_at: at(90), created_by: "u-1", layer: {} }, { revision: 1, action: "restore", created_at: at(99), created_by: "u-1" }],
    };
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) =>
      String(input).startsWith("/v1/_model_config") ? new Response(JSON.stringify(config), { status: 200 }) : base(input, init),
    );
    const el = await render(pseudo(<RoutingView />));
    const clean = (what: string) => expect(findUntranslatedText(el, { allow: ALLOW }), what).toEqual([]);
    clean("overview");
    // Every pane the tree opens, then the two that only a "+" and the title do.
    const rows = el.querySelectorAll("[role=tree] .etree-row").length;
    expect(rows).toBeGreaterThan(18);
    for (let i = 0; i < rows; i++) {
      const row = el.querySelectorAll<HTMLElement>("[role=tree] .etree-row")[i];
      if (!row) break; // a section's row folds it
      const name = row.textContent;
      await act(async () => row.click());
      await settle();
      clean(`row ${name}`);
      if (el.querySelectorAll("[role=tree] .etree-row").length < rows) {
        await act(async () => el.querySelectorAll<HTMLElement>("[role=tree] .etree-row")[i]!.click());
        await settle();
      }
    }
    for (const add of [0, 1]) {
      await act(async () => el.querySelectorAll<HTMLElement>(".routing-add")[add]!.click());
      await settle();
      clean(`add ${add}`);
    }
    await act(async () => el.querySelector<HTMLElement>(".console-title .routing-use")!.click());
    await settle();
    await act(async () => el.querySelector<HTMLElement>(".console-detail-body .routing-use")!.click());
    await settle();
    expect(el.querySelector(".routing-moves")).not.toBeNull();
    clean("history");
    // An unsaved change, checked.
    await select(el, (n) => n === "high");
    await act(async () => el.querySelectorAll<HTMLElement>(".routing-row-buttons button:not([aria-disabled=\"true\"])")[0]!.click());
    await settle();
    await act(async () => el.querySelectorAll<HTMLElement>(".routing-bar button")[1]!.click());
    await settle();
    expect(el.querySelector(".routing-bar .routing-moves")).not.toBeNull();
    clean("bar");
  });

  it("TestCost_ActivityHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(pseudo(<ActivityMonitor />));
    expect(el.querySelector(".console-meta-grid")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // The CPU row: its pseudo name is accented, so pick it by position.
    const rows = [...el.querySelectorAll("[role=tree] .etree-name")].map((n) => n.textContent ?? "");
    await select(el, (n) => n === rows[2]);
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestCost_MetricsDisabledHasNoUntranslatedText", async () => {
    const el = await render(pseudo(<MetricsDisabledEmpty enableHint={DEFAULT_METRICS_DISABLED_HINT} />));
    expect(el.querySelector("code")?.textContent).toBe("metrics.enabled: true");
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });
});

describe("cost & models in Ukrainian", () => {
  it("TestCost_LimitsRendersUkrainianWithLocaleNumbers", async () => {
    stubServer();
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <LimitsView />
      </LoomcycleI18nProvider>,
    );
    expect(el.querySelector(".console-title h2")?.textContent).toBe("Ліміти");
    expect(el.textContent).toContain("3 бюджети");
    // 4.2M tokens used, written with the Ukrainian decimal comma.
    expect(el.textContent).toContain("4,20M");
  });

  it("TestCost_ActivityRendersUkrainianUnits", async () => {
    stubServer();
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <ActivityMonitor />
      </LoomcycleI18nProvider>,
    );
    expect(el.querySelector(".console-title h2")?.textContent).toBe("Активність");
    expect(el.querySelector(".console-mark-warn")?.textContent).toBe("3 у черзі");
    expect(el.textContent).toContain("64 МБ");
  });
});
