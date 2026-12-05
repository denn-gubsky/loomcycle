// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { CODE_EDITOR_NAMESPACE, codeEditorEnglish } from "@loomcycle/code-editor";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import type { Principal } from "../api";
import SectionPage, { type SectionId } from "../pages/SectionPages";
import SnapshotsView from "../pages/SnapshotsView";
import AuditView from "../pages/AuditView";

// The system and compliance pages (RFC HQ P8f) in the pseudo-locale: every
// catalog string comes out accented, so a plain English word left on a page is
// a literal nobody extracted. Each page is mounted for real against a stubbed
// server with representative data, and every row of its tree is opened so each
// detail pane is checked too.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

// Text these pages show that is not theirs to translate.
const ALWAYS_ALLOWED: (string | RegExp)[] = [
  // components/console/parts.tsx (shared with the other areas' consoles, not
  // this area's): the breadcrumb's label, the tree's expand toggle and the
  // collapse / show buttons around this page's own (translated) pane name.
  "Breadcrumb",
  /\b(collapse|expand)\b/,
  "Collapse the",
  "Show the",
  // The pseudo-locale has no dates or lists of its own: Intl writes them in
  // English ("traces and metrics").
  /\band\b/,
  /\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\b/,
  /\b[AP]M\b/,
];

const NOW = new Date().toISOString();

const HEALTH = {
  ok: true,
  version: "v1.200.0",
  commit: "abc123",
  built: "2026-12-01",
  uptime_seconds: 7500,
  metrics_enabled: true,
  replica_id: "r-a",
  ui_api_level: 3,
  ui_bundle: { source: "embedded", ui_version: "v1.200.0" },
  warnings: ["grant temp_file_limit"],
  replicas: [
    { id: "r-a", hostname: "host-a", started_at: NOW, last_heartbeat_at: NOW, version: "v1" },
    { id: "r-b", hostname: "host-b", started_at: NOW, last_heartbeat_at: NOW, version: "v1" },
  ],
};

const TEAMS = {
  reconciled_at: NOW,
  teams: [
    { name: "sdlc", status: "written", active_def_id: "td_1" },
    { name: "release", status: "conflict", active_def_id: "td_2", detail: "taken" },
  ],
  deprecations: { config: [], runs: [{ kind: "tool", name: "Bashbox", count: 3 }] },
};

const SNAPSHOTS = [
  { id: "snap_a", created_at: NOW, label: "nightly", schema_version: 42, byte_size: 2048 },
  { id: "snap_b", created_at: NOW, schema_version: 42, byte_size: 512 },
];

const ENVELOPE = {
  schema_version: 42,
  checksum: "sha256:abc",
  sections: {
    agent_defs: { version: "1", entries: [{}, {}] },
    channels: { version: "1", entries: [] },
    capture_findings: {
      version: "1",
      entries: [{ section: "mcp_server_defs", tenant_id: "acme", name: "github", field: "headers", detector: "header" }],
    },
  },
};

const ERASURE = {
  tenant: "acme",
  subject: "alice",
  tier1_covered: { counts: { sessions: 3, memory: 30 }, total: 33 },
  tier2_uncovered: { counts: { usage: 4 }, total: 4 },
  tier3_residue: { rows: 12, sessions_examined: 3, truncated: true, scopes: ["user"] },
  access: { groups: ["ops"], lists: ["base"], tokens: [{ def_id: "tok_1", name: "cli" }] },
  notes: ["a note"],
};

const EVENTS = {
  total: 2,
  events: [
    { seq: 7, session_id: "s_1", run_id: "run_1", timestamp: NOW, type: "error", payload: { message: "x" } },
    { seq: 6, session_id: "s_1", run_id: "run_1", timestamp: NOW, type: "tool_call", payload: { name: "Read" } },
  ],
};

const REPAIR_DISCOVERY = { orphaned: 5, collisions: 0, skipped_global: 0, applied: false, moved: 0, candidate_tenants: ["acme"] };
const REPAIR_REPORT = {
  tenant: "acme",
  orphaned: 5,
  collisions: 1,
  skipped_global: 2,
  applied: false,
  moved: 0,
  groups: [
    { scope: "user", scope_id: "alice", rows: 3, collisions: 1 },
    { scope: "agent", scope_id: "alice", rows: 1, collisions: 0 },
    { scope: "user", scope_id: "bob", rows: 1, collisions: 0 },
  ],
};

const PRESETS = {
  units: [
    { name: "base", kind: "preset", description: "providers" },
    { name: "chat", kind: "bundle", description: "agents" },
  ],
};

const RETENTION = {
  no_trace_overrides: [],
  admin: true,
  enabled: true,
  pending_restart: true,
  interval_ms: 3_600_000,
  export_dir: "",
  defs_mode: "prune",
  defs_max_age_ms: 30 * 86_400_000,
  defs_keep_last_n: 3,
  chats_mode: "export+prune",
  chats_max_age_ms: 30 * 86_400_000,
  chats_internal_max_age_ms: 7 * 86_400_000,
  mem_mode: "off",
  mem_max_age_ms: 0,
  mem_content_mode: "off",
  mem_content_max_age_ms: 0,
  empty_dossier_mode: "off",
  empty_dossier_max_age_ms: 0,
  purgeable: { chats: 4, chats_internal: 0, mem: 2, agent: 3 },
};

const TELEMETRY = {
  tenant: "acme",
  policy: {
    endpoint: "https://otel.acme.example:4317",
    protocol: "grpc",
    headers_credential: "otel-headers",
    signals: ["traces", "metrics"],
    sampler_ratio: 0.25,
    content_capture: "on",
    content_max_chars: 2048,
    updated_at: "2026-11-10T09:00:00Z",
    updated_by: "ops",
  },
  status: {
    replica: "replica-7",
    exporting: true,
    exported_spans: 1234,
    dropped_spans: 5,
    export_failures: 2,
    last_success_at: "2026-11-11T08:00:00Z",
    last_error: "collector answered 503",
    last_error_at: "2026-11-11T07:00:00Z",
  },
  test: { ok: false, duration_ms: 40, error: "refused" },
};

const lane = (o: Record<string, number> = {}) => ({
  active: 1,
  max_concurrent: 4,
  reserved: 1,
  queued: 2,
  queued_background: 1,
  blocked_on_model: 1,
  grants: 118,
  preemptions: 2,
  ...o,
});

const LANES = {
  active: 3,
  queued: 1,
  lent: 1,
  per_user: { alice: 2 },
  providers: {
    "ollama-local": { active: 0, queued: 0, model_waiters: 1, models_in_flight: { "qwen3:latest": 1 } },
    anthropic: { active: 2, queued: 3, lanes: { chat: lane() }, models_in_flight: { "claude-sonnet": 4 } },
  },
};

function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url === "/healthz") return json(HEALTH);
      if (url === "/v1/_config/teams") return json(TEAMS);
      if (url.startsWith("/v1/_snapshots?")) return json({ entries: SNAPSHOTS });
      if (url.startsWith("/v1/_snapshots/")) return json({ id: "snap_a", json_content: ENVELOPE });
      if (url.startsWith("/v1/_erasure")) return json(ERASURE);
      if (url.startsWith("/v1/_events")) return json(EVENTS);
      if (url.includes("repair")) {
        const body = JSON.parse((init?.body as string) ?? "{}") as { tenant?: string };
        return json(body.tenant ? REPAIR_REPORT : REPAIR_DISCOVERY);
      }
      if (url === "/v1/_presets") return json(PRESETS);
      if (url.startsWith("/v1/_presets/")) return json({ yaml: "agents: {}\n" });
      if (url === "/v1/_env_template") return json({ env: "LOOMCYCLE_LISTEN_ADDR=127.0.0.1:8787\n" });
      if (url === "/v1/_retention") return json(RETENTION);
      if (url.startsWith("/v1/_telemetry")) return json(TELEMETRY);
      if (url === "/v1/_concurrency/stats") return json(LANES);
      if (url === "/v1/_state") return json({ state: "running", paused_runs_count: 0 });
      if (method === "POST" && url === "/v1/_pause") {
        return json({ state: "paused", duration_ms: 120, force_cancelled_count: 1, paused_runs_count: 2, warnings: ["w1"] });
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

let root: Root | undefined;
let host: HTMLElement | undefined;
beforeEach(() => {
  localStorage.clear();
  stubServer();
  vi.stubGlobal("confirm", () => true);
});
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

// The code editor's own strings (its fold gutter's "Unfold line" title, which
// CodeMirror adds only once it has computed a fold range, so not on every
// render) come from its package's catalog, as the app loads it in bundles.ts.
const PSEUDO_CATALOGS = [pseudoBundle(NAMESPACE, en), pseudoBundle(CODE_EDITOR_NAMESPACE, codeEditorEnglish)];

// A null principal is open mode, which every page treats as an admin.
async function render(node: ReactNode, principal: Principal | null = null, catalogs = PSEUDO_CATALOGS) {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () =>
    root!.render(
      <LoomcycleI18nProvider locale={catalogs[0] === uk ? "uk" : PSEUDO_LOCALE} catalogs={catalogs}>
        <MemoryRouter>
          <Routes>
            <Route element={<Outlet context={{ principal }} />}>
              <Route path="/" element={node} />
            </Route>
          </Routes>
        </MemoryRouter>
      </LoomcycleI18nProvider>,
    ),
  );
  await settle();
  return host;
}

const untranslated = (el: Element, allow: (string | RegExp)[]) => findUntranslatedText(el, { allow: [...ALWAYS_ALLOWED, ...allow] });

// walk opens each row of the page's tree in turn and checks the page each time.
async function walk(el: HTMLElement, allow: (string | RegExp)[]): Promise<string[]> {
  const found = new Set(untranslated(el, allow));
  const count = el.querySelectorAll("[role=tree] .etree-row").length;
  for (let i = 0; i < count; i++) {
    const row = el.querySelectorAll<HTMLElement>("[role=tree] .etree-row")[i];
    if (!row) continue;
    await act(async () => row.click());
    await settle();
    for (const s of untranslated(el, allow)) found.add(s);
  }
  return [...found];
}

const section = (id: SectionId) => <SectionPage id={id} />;

describe("the system pages leave no English in the pseudo-locale", () => {
  it("TestHealthView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(section("health"));
    expect(el.querySelectorAll("[role=tree] .etree-row").length).toBeGreaterThan(5);
    // Data: the server's version, commit, build date, bundle source, replica,
    // host and team ids, its warning, a team's detail, a removed tool's kind and name.
    const data = ["v1.200.0", "abc123", "embedded", "r-a", "r-b", "host-a", "host-b", "grant temp_file_limit"];
    expect(await walk(el, [...data, "sdlc", "release", "td_1", "td_2", "taken", "tool", "Bashbox", "v1"])).toEqual([]);
  });

  it("TestSnapshotsView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(<SnapshotsView />);
    expect(el.querySelectorAll("[role=tree] .etree-row").length).toBe(2);
    // Data: the snapshot ids and description, the envelope's section keys and a
    // finding's section, tenant, name, field and detector.
    const data = ["snap_a", "snap_b", "nightly", "agent_defs", "channels", "mcp_server_defs", "acme", "github", "headers", "header"];
    expect(await walk(el, [...data, /v42/])).toEqual([]);
  });

  it("TestErasureView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(section("erasure"));
    expect(untranslated(el, [])).toEqual([]);
    const input = el.querySelector<HTMLInputElement>(".erasure-lookup input")!;
    await act(async () => {
      const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
      setter.call(input, "alice");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => el.querySelector<HTMLFormElement>(".erasure-lookup")!.requestSubmit());
    await settle();
    expect(el.querySelector("[role=tree]")).not.toBeNull();
    // Data: the subject and tenant, the data kinds the report counts, a scope
    // value, the group, list and token names, and the server's note.
    const data = ["alice", "acme", "sessions", "memory", "usage", "user", "ops", "base", "cli", "tok_1", "a note"];
    expect(await walk(el, data)).toEqual([]);
  });

  it("TestAuditView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(<AuditView />);
    expect(el.querySelectorAll("[role=tree] .etree-row").length).toBe(2);
    // Data: the event types (wire values, also the type box's suggestions), the
    // payload previews and the run and session ids.
    const data = ["error", "tool_call", /\{.*\}/, "run_1", "s_1"];
    expect(await walk(el, data)).toEqual([]);
  });

  it("TestMaintenanceView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(section("maintenance"));
    // Data: the candidate tenant the discovery found.
    expect(untranslated(el, ["acme"])).toEqual([]);
    const input = el.querySelector<HTMLInputElement>(".maintenance-tenant")!;
    await act(async () => {
      const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
      setter.call(input, "acme");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await settle();
    expect(el.querySelectorAll("[role=tree] .etree-row").length).toBe(4);
    // Data: the tenant and the (scope, scope_id) groups; scope_id is a field
    // key the glossary keeps in English.
    const data = ["acme", "user", "agent", "alice", "bob", "scope_id"];
    expect(await walk(el, data)).toEqual([]);
  });

  it("TestRuntimeView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(section("runtime"));
    const pause = [...el.querySelectorAll<HTMLButtonElement>(".console-btn")][0]!;
    await act(async () => pause.click());
    await settle();
    expect(el.querySelector(".settings-warning")).not.toBeNull();
    // Data: the server's warning.
    expect(untranslated(el, ["w1"])).toEqual([]);
  });

  it("TestPresetsView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(section("presets"));
    expect(el.querySelectorAll("[role=tree] .etree-row").length).toBe(6);
    // Data: the unit names, their server-sent descriptions and kinds, the YAML.
    const data = ["base", "chat", "providers", "agents", "preset", "bundle", ".env.insecure.example", /agents: \{\}/, /LOOMCYCLE_\S+/];
    expect(await walk(el, data)).toEqual([]);
  });

  it("TestRetentionView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(section("retention"));
    expect(el.querySelectorAll("[role=tree] .etree-row").length).toBe(6);
    // Data: the families' modes (wire values) and the definition type counted.
    const data = ["export+prune", "prune", "off", "agent"];
    expect(await walk(el, data)).toEqual([]);
  });

  it("TestTelemetryView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(section("telemetry"));
    expect(el.querySelector(".telemetry-form")).not.toBeNull();
    // Data: the tenant, the replica, the saver, the server's errors and times;
    // the protocol names (wire values) in the select and the placeholder's example URL.
    const data = ["acme", "replica-7", "ops", "collector answered 503", "refused", /\d{4}-\d\d-\d\dT[\d:]+Z/, "http/protobuf", "grpc"];
    expect(untranslated(el, [...data, /https:\/\/otel\.example\.com:4318/])).toEqual([]);
  });

  it("TestLanesView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(section("lanes"));
    expect(el.querySelectorAll("[role=tree] .etree-row").length).toBe(4);
    // Data: provider ids, lane kinds, model ids and user ids.
    const data = ["ollama-local", "anthropic", "chat", "qwen3:latest", "claude-sonnet", "alice"];
    expect(await walk(el, data)).toEqual([]);
  });

  it("TestSectionPage_ForbiddenPseudoLocaleLeavesNoEnglish", async () => {
    const viewer: Principal = { tenant_id: "acme", subject: "bob", scopes: [], is_admin: false, legacy: false };
    const el = await render(section("health"), viewer);
    expect(el.querySelector(".settings-help")).not.toBeNull();
    expect(untranslated(el, [])).toEqual([]);
  });
});

describe("the system pages in Ukrainian", () => {
  it("TestSectionPage_RendersUkrainian", async () => {
    const el = await render(section("lanes"), null, [uk]);
    expect(el.textContent).toContain("черга запусків");
    expect(el.querySelector("h2")?.textContent).toBe("Потоки");
  });

  it("TestSectionPage_ForbiddenHeadingIsTheNavLabel", async () => {
    const viewer: Principal = { tenant_id: "acme", subject: "bob", scopes: [], is_admin: false, legacy: false };
    const el = await render(section("health"), viewer, [uk]);
    expect(el.querySelector("h2")?.textContent).toBe("стан");
    expect(el.textContent).toContain("Ця сторінка недоступна");
  });
});
