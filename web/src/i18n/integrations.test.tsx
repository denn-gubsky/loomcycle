// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE, type CatalogBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import IntegrationsView from "../pages/IntegrationsView";

// The Integrations page (RFC HQ P9a) in the pseudo-locale: every catalog string
// comes out accented, so a plain English word left on the page is a literal
// nobody extracted. The page is mounted against a stubbed server holding one
// integration of each family, every row of its tree is opened (so each family's
// overview and each definition's detail pane is checked), and each family's
// create form and the webhook's fork form are opened and submitted, so their
// fields and their checks' messages are checked too.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const NOW = "2026-12-01T10:00:00Z";

// Text this page shows that is not its to translate.
// Order matters: a pattern removes its match before the next one runs, so the
// whole values (URLs, names, env-var names) go before the field-key pattern.
const ALWAYS_ALLOWED: (string | RegExp)[] = [
  // A field key with its format (JSON is kept in English by the glossary).
  "event_shapes (JSON)",
  // A name field's example and the integrations' names: definition names are
  // ASCII identifiers by rule, so the examples stay English.
  /\b(github-push|my-card|peer-researcher|team-memory|peer-docs)(-old)?\b/,
  // The forms' example values: URLs, env-var names, credential refs, JSONPaths,
  // event names, header names, JSON.
  /https?:\/\/\S+/,
  /\bLOOMCYCLE_[A-Z0-9_{}a-z]*/,
  /\$cred:([a-z-]+|<name>)/,
  "${run.user_bearer}",
  /\$\.[a-z_.]+/,
  "X-Hub-Signature-256",
  /tenant\/\{tenant_id\}\//,
  /\{"star".*\}/,
  /\[\{"path".*\}\]/,
  // A JSON field's text (the filters a fork starts from): data.
  /"[a-z_$.]+"/,
  /\b(researcher|peer-token|jobs|repo|Acme Inc|push|pull_request)\b/,
  // components/console/parts.tsx (another area's, shared): the tree's expand
  // toggle and the collapse / show buttons around this page's (translated) pane name.
  /\b(collapse|expand)\b/,
  "Collapse the",
  "Show the",
  // Field keys of a definition (auth.secret, dedup_key, tenancy_strategy.kind…),
  // written as the definition spells them in every language.
  /\b[a-z][A-Za-z0-9]*(?:[._][a-z0-9]+)+\b/,
  // Version marks (v2).
  /\bv\d+\b/,
  // Field keys the form shows as labels: the list editor's (vars) and one
  // with its format (JSON is kept in English by the glossary).
  /\bvars\b/,
  // Wire values shown as the definition spells them: delivery modes, auth
  // kinds, memory-backend kinds, trust levels, A2A bindings and schemes, the
  // forge presets (product names) and the capabilities.
  /\b(spawn|channel|team|sync|hmac|bearer|inprocess|remote|proposed|asserted|none|github|gitea|gitlab|http|apiKey|oauth2|mtls|jsonrpc|grpc|rest|streaming|endpoint|binding|description)\b/,
  // A sync delivery's scope and direction options, each shown alone as the
  // definition spells it (RFC IC P4).
  /^(tenant|user|pull|push|both)$/,
];

const DEF_ROW = (name: string, version: number, definition: Record<string, unknown>, over: Record<string, unknown> = {}) => ({
  def_id: `${name}_v${version}`,
  name,
  version,
  created_at: NOW,
  created_by_agent_id: "builder",
  definition,
  ...over,
});

const WEBHOOK = {
  description: "pushes from the forge",
  enabled: true,
  delivery: "spawn",
  agent: "intake",
  provider: "github",
  events: ["push"],
  auth: { secret: "$cred:hook-secret" },
  user_bearer: "$cred:forge-token",
  user_tier: "high",
  dedup_key: ["$.ref"],
  dedup_ttl_seconds: 60,
  rate_limit: { requests_per_minute: 10, burst: 2 },
  body_size_limit_bytes: 1000,
  on_complete: [{}],
  filters: [{ path: "$.ref", op: "eq", value: "main" }],
  event_shapes: { star: ["$.action"] },
  user_credentials_from_env: { jobs: "LOOMCYCLE_JOBS_BEARER" },
  payload_mapping: { repo: "$.repository.full_name" },
  sync_response: { enabled: true, timeout_ms: 5000 },
};

const DEFS: Record<string, { name: string; def: Record<string, unknown> }> = {
  webhookdef: { name: "github-push", def: WEBHOOK },
  a2aservercarddef: {
    name: "my-card",
    def: {
      description: "public card",
      provider: { organization: "Acme Inc", url: "https://acme.example.com" },
      capabilities: { streaming: true, push_notifications: true },
      exposed_agents: [{ agent_name: "researcher" }, {}],
      security_schemes: [{ kind: "http", scheme: "bearer" }],
      sign_with_key_env: "LOOMCYCLE_A2A_CARD_SIGNING_KEY",
    },
  },
  a2aagentdef: {
    name: "peer-researcher",
    def: {
      endpoint: "https://peer.example.com/a2a",
      binding: "jsonrpc",
      auth: { scheme: "http", bearer_credential_ref: "peer-token" },
      expected_skills: [{ id: "search", required: true }, { id: "summarize" }],
      verify_signed_card: true,
    },
  },
  memorybackenddef: {
    name: "team-memory",
    def: {
      kind: "remote",
      config: { base_url: "https://peer.example:8787", api_key_env: "LOOMCYCLE_PEER_MEMORY_KEY" },
      tenancy_strategy: { kind: "key_per_tenant", env_pattern: "LOOMCYCLE_MEMORY_KEY_{tenant_id}" },
      fallback_on_error: "inprocess",
      health_check_interval_seconds: 30,
    },
  },
  documentsourcedef: {
    name: "peer-docs",
    def: {
      config: { base_url: "https://peer.example:8787", api_version: "v1", api_key_env: "LOOMCYCLE_PEER_DOC_KEY" },
      tenancy_strategy: { kind: "key_per_tenant", env_pattern: "LOOMCYCLE_PEER_{tenant_id}_KEY" },
      trust: "asserted",
    },
  },
};

// Data the stubbed server holds: names, ids, descriptions, values.
const DATA: (string | RegExp)[] = [
  "acme",
  "beta",
  "true",
  "late",
  "builder",
  "intake",
  "high",
  "main",
  "eq",
  "star",
  "search",
  "summarize",
  "bad_signature",
  "pushes from the forge",
  "public card",
  /_v\d\b/,
  /\d{4}-\d\d-\d\dT[\d:]+Z/,
  /\d{4}-\d\d-\d\d/,
];

function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      const names = /^\/v1\/_(\w+)\/names$/.exec(url);
      if (names) {
        const d = DEFS[names[1]!]!;
        return json({
          names: [{ name: d.name, version_count: 2, latest_version: 2, last_updated: NOW, active_def_id: `${d.name}_v2`, tenant_id: "acme" },
            { name: `${d.name}-old`, version_count: 1, latest_version: 1, last_updated: NOW, tenant_id: "beta" }],
        });
      }
      const dispatch = /^\/v1\/_(\w+)$/.exec(url);
      if (dispatch && init?.method === "POST") {
        const d = DEFS[dispatch[1]!]!;
        const body = JSON.parse(String(init.body)) as { op: string; name?: string };
        if (body.op === "list") {
          return json({
            versions: [
              DEF_ROW(body.name ?? d.name, 2, d.def, { parent_def_id: `${body.name}_v1` }),
              DEF_ROW(body.name ?? d.name, 1, d.def, { retired: true, bootstrapped_from_static: true }),
            ],
          });
        }
        if (body.op === "get") {
          return json({
            status: {
              deliveries: { accepted: 1200, duplicate: 1, ping: 1, ignored: 0, filtered: 2, refused: { bad_signature: 1 }, other: { late: 1 }, last_at: NOW },
            },
          });
        }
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

async function render(node: ReactNode, catalogs: CatalogBundle[] = [pseudoBundle(NAMESPACE, en)]) {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () =>
    root!.render(
      <LoomcycleI18nProvider locale={catalogs[0] === uk ? "uk" : PSEUDO_LOCALE} catalogs={catalogs}>
        <MemoryRouter initialEntries={["/integrations"]}>
          <Routes>
            <Route element={<Outlet context={{ principal: null }} />}>
              <Route path="/integrations/*" element={node} />
            </Route>
          </Routes>
        </MemoryRouter>
      </LoomcycleI18nProvider>,
    ),
  );
  await settle();
  return host;
}

const untranslated = (el: Element, extra: (string | RegExp)[] = []) =>
  findUntranslatedText(el, { allow: [...ALWAYS_ALLOWED, ...DATA, ...extra] });

async function click(el: HTMLElement | null | undefined) {
  expect(el).toBeTruthy();
  await act(async () => el!.click());
  await settle();
}

// Every button in the open modal that adds a row, every radio and checkbox,
// then the primary button: each state of the form is checked on the way.
async function exerciseModal(el: HTMLElement, found: Set<string>) {
  const modal = () => el.querySelector<HTMLElement>(".modal")!;
  const check = () => untranslated(el).forEach((s) => found.add(s));
  check();
  for (const b of [...modal().querySelectorAll<HTMLButtonElement>(".library-schema-hint-toggle")]) await click(b);
  check();
  for (const input of [...modal().querySelectorAll<HTMLInputElement>("input[type=radio], input[type=checkbox]")]) {
    await click(input);
    check();
  }
  await click(modal().querySelector<HTMLButtonElement>(".modal-buttons .primary"));
  check();
}

describe("the Integrations page leaves no English in the pseudo-locale", () => {
  it("TestIntegrationsView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(<IntegrationsView />);
    const rows = () => el.querySelectorAll<HTMLElement>("[role=tree] .etree-row");
    // Five families, two integrations each.
    expect(rows().length).toBe(15);
    const found = new Set(untranslated(el));
    for (let i = 0; i < rows().length; i++) {
      await click(rows()[i]);
      untranslated(el).forEach((s) => found.add(s));
    }
    // An integration's other versions open too.
    await click(el.querySelectorAll<HTMLButtonElement>(".integ-version")[1]);
    untranslated(el).forEach((s) => found.add(s));
    expect([...found]).toEqual([]);
  });

  it("TestIntegrationEditModal_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(<IntegrationsView />);
    const found = new Set<string>();
    const families = () => [...el.querySelectorAll<HTMLElement>("[role=tree] > li > .etree-row")];
    expect(families().length).toBe(5);
    for (let i = 0; i < 5; i++) {
      // The family's overview, its "+ New" button, the create form.
      await click(families()[i]);
      await click(el.querySelector<HTMLButtonElement>(".console-primary"));
      expect(el.querySelector(".modal")).not.toBeNull();
      await exerciseModal(el, found);
      // A name, so the form's own checks speak next.
      const name = el.querySelector<HTMLInputElement>("#int-name")!;
      await act(async () => {
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(name, "fresh");
        name.dispatchEvent(new Event("input", { bubbles: true }));
      });
      await click(el.querySelector<HTMLButtonElement>(".modal-buttons .primary"));
      expect(el.querySelector(".modal-err")).not.toBeNull();
      untranslated(el).forEach((s) => found.add(s));
      await click(el.querySelector<HTMLButtonElement>(".modal-buttons button:not(.primary)"));
      expect(el.querySelector(".modal")).toBeNull();
    }
    // The webhook's fork form, filled from a definition that uses most fields.
    await click(el.querySelectorAll<HTMLElement>("[role=tree] .etree-row")[1]);
    // The header's last plain button is Edit (the crumbs come first, Retire after).
    await click([...el.querySelectorAll<HTMLButtonElement>(".console-detail-header button:not(.danger)")].at(-1));
    expect(el.querySelector<HTMLInputElement>("#int-name")!.value).toBe("github-push");
    await exerciseModal(el, found);
    expect([...found]).toEqual([]);
  }, 30_000); // five create forms and a fork form, every control clicked: slower than the 5 s default on a CI runner
});

describe("the Integrations page in Ukrainian", () => {
  it("TestIntegrationsView_RendersUkrainian", async () => {
    const el = await render(<IntegrationsView />, [uk]);
    expect(el.querySelector("h2")!.textContent).toBe("Інтеграції");
    expect(el.textContent).toContain("Те, що з’єднує це середовище виконання із зовнішнім світом.");
  });
});
