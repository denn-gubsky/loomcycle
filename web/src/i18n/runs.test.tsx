// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import type { Agent, InterruptRow, TranscriptEvent } from "../api";
import RunView from "../pages/RunView";
import AgentsView from "../pages/AgentsView";
import InterruptInbox from "../pages/InterruptInbox";
import LiveRunPane from "../components/LiveRunPane";
import DraftPanel from "../components/DraftPanel";
import CaptureDisabledBadge from "../components/CaptureDisabledBadge";
import ViewToggle from "../components/ViewToggle";
import Breadcrumbs from "../components/Breadcrumbs";

// The runs area (RFC HQ P8a) rendered in the pseudo-locale: every catalog string
// comes out accented, so a plain English word left on the page is a literal
// nobody extracted.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
  localStorage.clear();
});

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

// A page under the Layout's outlet context (the user the run views read).
async function render(node: ReactNode, opts: { locale?: "pseudo" | "uk"; path?: string } = {}): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  const ctx = { userId: "alice", runsUserId: "alice", principal: null, focusTenant: "" };
  const page = (
    <MemoryRouter initialEntries={[opts.path ?? "/x"]}>
      <Routes>
        <Route element={<Outlet context={ctx} />}>
          <Route path="/x" element={node} />
        </Route>
      </Routes>
    </MemoryRouter>
  );
  const wrapped =
    opts.locale === "uk" ? (
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        {page}
      </LoomcycleI18nProvider>
    ) : (
      <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
        {page}
      </LoomcycleI18nProvider>
    );
  await act(async () => root!.render(wrapped));
  await settle();
  return host;
}

const HOUR_AGO = new Date(Date.now() - 3_600_000 * 2).toISOString();
const IN_AN_HOUR = new Date(Date.now() + 3_600_000).toISOString();

function agent(over: Partial<Agent>): Agent {
  return {
    agent_id: "a1",
    run_id: "r1",
    session_id: "s1",
    agent: "researcher",
    parent_agent_id: null,
    user_id: "alice",
    status: "running",
    started_at: HOUR_AGO,
    completed_at: null,
    stop_reason: null,
    error: null,
    usage: { input_tokens: 10, output_tokens: 5, model: "m1" },
    last_heartbeat_at: null,
    live: true,
    ...over,
  } as Agent;
}

const AGENTS: Agent[] = [
  agent({ interactive: true }),
  agent({ agent_id: "a2", run_id: "r2", agent: "helper", parent_run_id: "r1", awaited_state: "interrupted" }),
  agent({ agent_id: "a3", run_id: "r3", agent: "worker", status: "failed", error: "boom", resident: true }),
];

// Both labelled bands, so the walk reads each label (RFC IQ).
const RECOMMENDED = { Yes: 1, No: 0.7 };

const INTERRUPT: InterruptRow = {
  interrupt_id: "i1",
  run_id: "r1",
  kind: "ask",
  status: "pending",
  question: "Ship it?",
  options: ["Yes", "No"],
  allow_other: true,
  recommended: RECOMMENDED,
  context_data: "ctx data",
  priority: "high",
  created_at: HOUR_AGO,
  expires_at: IN_AN_HOUR,
  agent_name: "researcher",
};

function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url === "/v1/_library/agents") return json({ entries: [{ name: "researcher", context_window: 200000 }] });
      if (url.startsWith("/v1/users/alice/agents")) return json({ agents: AGENTS });
      if (url.startsWith("/v1/users/alice/interrupts")) return json({ interrupts: [INTERRUPT] });
      if (url === "/v1/runs/r1") return json(agent({ spec: { compaction: { enabled: false } } }));
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

// Text no translation touches: data the stubs return (agent names, ids, a
// question and its options, a model), identifiers shown as code (tool names,
// event kinds in the terminal's kind column), and the shared console parts'
// collapse button ("Collapse the …" / "Show the …"), which another area owns.
const DATA = [
  "researcher",
  "helper",
  "worker",
  "alice",
  "Ship it?",
  "Yes",
  "No",
  "ctx data",
  "boom",
  "m1",
  "local-model",
  "ollama-local",
  "Collapse the",
  "Show the",
];

// The run form's field labels are the request's field names, and its
// placeholders example values.
const FORM = [
  "user_id",
  "user_tier",
  "allowed_hosts",
  "web_search_filter",
  "api.example.com, docs.example.com",
  '{"repo": "acme/widgets"}',
];

// The tree items and the detail header are the shared console parts, which
// label their own caret and breadcrumb (another area's text).
const PARTS = ["collapse", "expand", "Breadcrumb"];

// findUntranslatedText strips the allowed strings in order: the longest first,
// so a short one ("queued") never cuts a longer one ("call_queued") in half.
const allow = (...lists: (string | RegExp)[][]) =>
  lists.flat().sort((a, b) => (typeof b === "string" ? b.length : 0) - (typeof a === "string" ? a.length : 0));

describe("the runs area in the pseudo-locale", () => {
  it("TestRunsI18n_RunViewHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(<RunView />);
    expect(el.textContent).toContain("Ńéŵ");
    expect(findUntranslatedText(el, { allow: allow(DATA, FORM) })).toEqual([]);

    // The other two modes: fan-out and orchestrator.
    const modes = [...el.querySelectorAll<HTMLButtonElement>(".console-segmented button")];
    for (const b of modes.slice(1)) {
      await act(async () => b.click());
      await settle();
      expect(findUntranslatedText(el, { allow: allow(DATA, FORM) })).toEqual([]);
    }
  });

  it("TestRunsI18n_RunsListHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(<AgentsView />);
    expect(el.querySelectorAll(".run-row").length).toBe(3);
    expect(findUntranslatedText(el, { allow: allow(DATA) })).toEqual([]);
  });

  it("TestRunsI18n_InterruptInboxHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(<InterruptInbox />);
    expect(el.textContent).toContain("Ship it?");
    // The expiry instant in a title is the server's own timestamp, "ask" the
    // interrupt's kind, and the dates come from the formatter, which writes the
    // pseudo-locale's dates in English.
    const date = /\w{3} \d{1,2}, \d{4}, \d{1,2}:\d{2}\s[AP]M/;
    expect(findUntranslatedText(el, { allow: allow(DATA, PARTS, [IN_AN_HOUR, "ask"], [date]) })).toEqual([]);
  });

  it("TestRunsI18n_LivePaneHasNoUntranslatedText", async () => {
    stubServer();
    const ev = (seq: number, event: Record<string, unknown>): TranscriptEvent =>
      ({ seq, ts_ns: 0, type: String(event.type), event }) as unknown as TranscriptEvent;
    const events = [
      ev(1, { type: "queued", admission: { reason: "user_cap", position: 2 } }),
      ev(2, { type: "admitted", admission: { wait_ms: 1500 } }),
      ev(3, { type: "call_queued", admission: { provider: "ollama-local", reason: "models_in_flight" } }),
      ev(4, { type: "usage", usage: { input_tokens: 1200, output_tokens: 300, model: "local-model", provider: "ollama-local", max_context_tokens: 32768 } }),
      ev(5, { type: "limit", limit: { severity: "soft", scope: "tenant", used: 900, limit: 1000, window: "month" } }),
      ev(6, { type: "capability_inert", capability_inert: { gate: "acl", tool: "Bash" } }),
      ev(7, { type: "context_compaction", context_compaction: { before_tokens: 9000, after_tokens: 1000 } }),
      ev(8, { type: "awaiting_input" }),
      ev(9, { type: "context_evict", context_evict: { phase: "requested", tool_use_ids: ["t1"] } }),
      ev(10, { type: "context_evict", context_evict: { phase: "applied", tool_use_ids: ["t1"], freed_chars: 4000 } }),
    ];
    const el = await render(
      <LiveRunPane
        events={events}
        status="running"
        agentId="a1"
        sessionId="s1"
        runId="r1"
        error={null}
        onCancel={() => {}}
        onSend={() => {}}
        onCompact={() => {}}
        awaitingInput
        lastUsage={{ model: "local-model" } as never}
      />,
    );
    // The terminal's kind column and the "tok/s"-free usage line are wire
    // names; the context method reads the run's spec.
    const kinds = [...el.querySelectorAll(".tl-kind")].map((k) => k.textContent!.trim());
    const usage = el.querySelector(".tl-usage .tl-payload")?.textContent ?? "";
    expect(el.querySelector(".ctx-method")?.textContent).toContain("ɱáñúáļ");
    expect(findUntranslatedText(el, { allow: allow(DATA, kinds, [usage, "Bash", "tenant", "soft"]) })).toEqual([]);
  });

  it("TestRunsI18n_LivePaneInterruptionHasNoUntranslatedText", async () => {
    const el = await render(
      <LiveRunPane
        events={[]}
        status="running"
        agentId="a1"
        sessionId="s1"
        error={null}
        onCancel={() => {}}
        pendingInterrupt={{ question: "Ship it?", options: ["Yes", "No"], allowOther: true, recommended: RECOMMENDED, priority: "high" } as never}
        onAnswerInterrupt={() => {}}
      />,
    );
    expect(findUntranslatedText(el, { allow: allow(DATA) })).toEqual([]);
  });

  it("TestRunsI18n_PanesHaveNoUntranslatedText", async () => {
    const draft = agent({ status: "configured", draft: { prompt: { segments: [] } } as never });
    const el = await render(
      <div>
        <DraftPanel agent={draft} onDraftChange={() => {}} onDiscarded={() => {}} />
        <CaptureDisabledBadge def={{ capture_disabled: { stripped_credentials: ["jobs"] } }} />
        <ViewToggle mode="panels" onChange={() => {}} />
        <Breadcrumbs ancestors={[{ agent_id: "a0", agent: "lead", inResultSet: true }]} selected={AGENTS[0]} />
      </div>,
    );
    // The capture hint names config fields as written (enabled: true,
    // user_credentials, user_credentials_from_env) and the listed key.
    expect(
      findUntranslatedText(el, {
        allow: allow(DATA, ["lead", "jobs", "enabled: true", "user_credentials_from_env", "user_credentials"]),
      }),
    ).toEqual([]);
  });
});

describe("the runs area in Ukrainian", () => {
  it("TestRunsI18n_RunsListRendersUkrainian", async () => {
    stubServer();
    const el = await render(<AgentsView />, { locale: "uk" });
    expect(el.querySelector("h2")?.textContent).toBe("Запуски");
    expect(el.textContent).toContain("3 запуски");
    expect(el.textContent).toContain("питає вас");
  });
});
