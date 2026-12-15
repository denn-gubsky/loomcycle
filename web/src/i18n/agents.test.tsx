// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { DEF_FIELDS_NAMESPACE, defFieldsEnglish } from "@loomcycle/def-fields";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import { useCountdown, useDuration } from "./agents";
import SchedulesView from "../pages/SchedulesView";
import TeamsView from "../pages/TeamsView";
import FontsPanel from "../pages/designs/FontsPanel";
import AgentDetailPane from "../components/AgentDetailPane";
import { MemoryTab, InterruptsTab, ChannelsTab } from "../components/AgentDetailTabs";
import { TeamWalkView, type TeamWalkViewProps } from "../components/TeamWalkPane";
import TeamRunModal, { TeamRunVars } from "../components/TeamRunModal";
import { TeamCheckPanel } from "../components/TeamCheckPanel";
import TeamOwnDefinitionsPanel from "../components/TeamOwnDefinitionsPanel";
import ScheduleCreateForm from "../components/ScheduleCreateForm";
import ScheduleForkForm from "../components/ScheduleForkForm";
import { emptyWalk, foldWalk } from "../lib/walkView";
import type { Agent } from "../api";

// The agents area (RFC HQ P8b) in the pseudo-locale: every catalog string comes
// out accented, so an English word left on the page is a literal nobody
// extracted. The server is stubbed with representative data so the populated
// views render, not only their empty states.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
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

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(<MemoryRouter>{node}</MemoryRouter>));
  await settle();
  return host;
}

// The Teams page embeds the def-fields hooks controls, translated in their own
// namespace: their catalog is pseudo-localized too.
const pseudo = (node: ReactNode) => (
  <LoomcycleI18nProvider
    locale={PSEUDO_LOCALE}
    catalogs={[pseudoBundle(NAMESPACE, en), pseudoBundle(DEF_FIELDS_NAMESPACE, defFieldsEnglish)]}
  >
    {node}
  </LoomcycleI18nProvider>
);

// Identifiers the pages show as they are in every language (the glossary's
// "Keep in English"): field keys, wire values, event types, ids and names the
// fixtures below supply. Each entry says what it is.
const IDENTIFIERS: (string | RegExp)[] = [
  // Data from the fixtures: schedule, team, agent, user, model and run names.
  "nightly-digest",
  "yaml-digest",
  "triage",
  "writer",
  "alice",
  "claude-sonnet-5-5",
  // Wire values shown as they are: run statuses, schedule statuses, hook kinds.
  /\b(running|completed|failed|skipped_overlap)\b/g,
  "channel.publish",
  // Field keys shown as labels in the schedule's grid and forms.
  /\b(cron|user_tier_schedules|user_tier|timezone|enabled|max_fires|concurrency_policy|catch_up_max|user_id|user_credentials|def_id|true|forbid|UTC)\b/g,
  // Event types on the transcript's cards (tool_call · Read, text).
  /\b(tool_call|tool_result|text|Read)\b/g,
  // Version marks (v3).
  /\bv\d+\b/g,
  // Dates and times come from useFormat, which writes the pseudo-locale in
  // English; they follow the page's language in uk and ru.
  /\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) \d+, \d{4}, \d+:\d+ (AM|PM)\b/g,
  /\b\d+:\d+:\d+ (AM|PM)\b/g,
  // The shared console parts (console/parts.tsx), the run breadcrumbs and the
  // view toggle belong to other areas of the translation (RFC HQ P8) and are
  // translated there: their own words are allowed here.
  /Collapse the /g,
  /\b(collapse|expand|Breadcrumb|agent hierarchy|agent detail view mode|panels|terminal)\b/g,
  "← runs",
];

// The test's own extra allowances go first: a value like alice@example.com must
// be stripped whole before "alice" is.
const allowed = (el: Element, more: (string | RegExp)[] = []) =>
  findUntranslatedText(el, { allow: [...more, ...IDENTIFIERS] });

// A page that reads the signed-in principal from the layout's outlet context.
const withLayout = (node: ReactNode) => (
  <Routes>
    <Route
      element={
        <Outlet
          context={{
            userId: "alice",
            runsUserId: "alice",
            focusTenant: "",
            principal: { tenant_id: "acme", subject: "ops", scopes: ["substrate:admin"], is_admin: true, legacy: false },
          }}
        />
      }
    >
      <Route path="*" element={node} />
    </Route>
  </Routes>
);

const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });

function stubSchedules() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const body = init?.body ? JSON.parse(String(init.body)) : {};
      if (url === "/v1/_schedules/list-all") {
        return json({
          entries: [
            {
              name: "nightly-digest",
              source: "both",
              in_static: true,
              in_substrate: true,
              active_def_id: "sdf_1",
              latest_version: 3,
              acl_owner: { tenant_id: "acme", subject: "alice", token_retired: true },
            },
            { name: "yaml-digest", source: "static-only", in_static: true, in_substrate: false },
          ],
        });
      }
      if (url === "/v1/_schedules/sdf_1/state") {
        return json({
          def_id: "sdf_1",
          next_run_at: "2099-01-01T00:00:00Z",
          last_run_at: "2026-12-01T00:00:00Z",
          last_status: "failed",
          last_error: "boom",
          fire_count: 4,
          slot_at: "2026-12-01T00:00:00Z",
          claimed_by: "replica-a",
          missed_slots: 2,
          active_runs: [{ def_id: "sdf_1", run_id: "run_1", slot_at: "2026-12-01T00:00:00Z", started_at: "", catch_up: true }],
        });
      }
      if (url === "/v1/_scheduledef" && body.op === "get") {
        return json({
          def_id: "sdf_1",
          name: "nightly-digest",
          version: 3,
          created_at: "2026-11-01T00:00:00Z",
          retired: false,
          bootstrapped_from_static: false,
          definition: {
            schedule: "0 6 * * *",
            user_id: "alice",
            max_fires: 0,
            on_complete: [{ kind: "channel.publish", channel: "results" }],
          },
        });
      }
      if (url === "/v1/_scheduledef" && body.op === "list") {
        return json({
          versions: [
            { def_id: "sdf_1", name: "nightly-digest", version: 3, created_at: "", retired: false, bootstrapped_from_static: false },
            { def_id: "sdf_0", name: "nightly-digest", version: 2, created_at: "", retired: true, bootstrapped_from_static: true },
          ],
        });
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

const teamDef = {
  entry: "draft",
  vars: { tone: "formal" },
  local: { agents: { writer: { model: "claude-sonnet-5-5", tools: ["Read"] } } },
  states: [
    { state: "draft", handler: { kind: "agent", agent: "./writer" } },
    { state: "done", handler: { kind: "terminal" } },
  ],
  transitions: [{ from: "draft", to: "done", on: "success" }],
};

function stubTeams() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const body = init?.body ? JSON.parse(String(init.body)) : {};
      if (url === "/v1/_teamdef/names") {
        return json({
          names: [
            { name: "triage", tenant_id: "acme", version_count: 2, active_def_id: "tdf_1", latest_version: 2, last_updated: "2026-12-01T00:00:00Z" },
            { name: "triage", version_count: 1, active_def_id: "tdf_9", latest_version: 1, active_source: "config" },
          ],
        });
      }
      if (url === "/v1/_hookdef/names") return json({ names: [] });
      if (url === "/v1/_teamdef" && body.op === "get") return json({ def_id: "tdf_1", name: "triage", definition: teamDef });
      if (url === "/v1/_teamdef") return json({ diagram: "stateDiagram-v2\n  draft --> done" });
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

function walkRun(p: Partial<Agent> = {}): Agent {
  return {
    agent_id: "team:triage",
    run_id: "run_walk",
    session_id: "s",
    agent: "team:triage",
    parent_agent_id: "a_parent",
    parent_run_id: "run_parent",
    user_id: "alice",
    status: "running",
    started_at: "2026-10-01T10:00:00Z",
    completed_at: null,
    stop_reason: null,
    error: null,
    usage: {},
    last_heartbeat_at: null,
    live: true,
    spec: { team: { name: "triage", def_id: "tdf_1", version: 2, vars: { tone: "" } } },
    ...p,
  } as Agent;
}

function walkProps(): TeamWalkViewProps {
  const view = foldWalk(emptyWalk("run_walk"), [
    {
      runId: "m1",
      agentId: "a_m1",
      agent: "writer",
      status: "running",
      ts: "2026-10-01T10:00:00Z",
      state: "draft",
      stateVisit: 1,
      startedAt: "2026-10-01T10:00:00Z",
      parentRunId: "run_walk",
      awaited: "review",
      holdExpiresAt: "2026-10-01T10:05:00Z",
      inputTokens: 120,
      outputTokens: 30,
    },
  ]);
  const noop = async () => {};
  return {
    runId: "run_walk",
    walk: walkRun(),
    view,
    interrupts: [
      {
        interrupt_id: "int_1",
        run_id: "run_walk",
        kind: "question",
        status: "pending",
        question: "breakpoint: paused before dispatching state \"draft\" (2 of 3 runs pending)",
        created_at: "2026-10-01T10:00:00Z",
      } as never,
    ],
    breakpoints: { kind: "ready", data: { run_id: "run_walk", armed: ["draft:review"], review_ttl_seconds: 300 } },
    graph: { kind: "ready", source: "stateDiagram-v2", svg: "<svg></svg>", renderErr: "" },
    highlight: "draft",
    now: Date.parse("2026-10-01T10:00:00Z"),
    actions: { review: noop, resolvePause: noop, saveBreakpoints: noop, cancelWalk: noop },
  };
}

function stubRun() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/v1/runs/run_1") {
        return json({
          agent_id: "a_1",
          run_id: "run_1",
          session_id: "s_1",
          agent: "writer",
          user_id: "alice",
          status: "completed",
          started_at: "2026-10-01T10:00:00Z",
          completed_at: "2026-10-01T10:00:02Z",
          error: "boom",
          usage: { model: "claude-sonnet-5-5", input_tokens: 10, output_tokens: 5 },
          interactive: true,
        });
      }
      if (url === "/v1/sessions/s_1/transcript") {
        return json({
          events: [
            { seq: 1, ts_ns: 1, type: "tool_call", run_id: "run_1", event: { type: "tool_call", tool_use: { id: "t1", name: "Read" } } },
            { seq: 2, ts_ns: 2, type: "text", run_id: "run_1", event: { type: "text", text: "hello" } },
          ],
        });
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

describe("no untranslated text in the agents area", () => {
  it("TestSchedulesView_PseudoLocaleLeavesNoEnglish", async () => {
    stubSchedules();
    const el = await render(pseudo(<SchedulesView />));
    expect(el.textContent).toContain("nightly-digest");
    expect(el.querySelector(".schedule-hook")).not.toBeNull();
    // The hook's own fields (channel=results) are code; replica-a and boom are
    // server data; the ISO instants are shown as the server sent them.
    expect(allowed(el, ["replica-a", "boom", "results", "run_1", "sdf_1", "sdf_0"])).toEqual([]);
  });

  it("TestScheduleHookForm_PseudoLocaleLeavesNoEnglish", async () => {
    stubSchedules();
    const el = await render(pseudo(<SchedulesView />));
    const add = el.querySelector<HTMLButtonElement>(".sched-hooks-block > .console-btn");
    expect(add).not.toBeNull();
    await act(async () => add!.click());
    await settle();
    const form = el.querySelector<HTMLFormElement>(".schedule-hook-form");
    expect(form).not.toBeNull();
    // The hook form's labels and options are the hook's own field keys and wire
    // values (kind, channel, server, tool, scope, key; agent/user/global), and
    // its placeholders are example identifiers: all as the API spells them.
    // The kinds go first, before their words are stripped one by one.
    const hookIds = [
      "channel.publish",
      "mcp.call",
      "memory.set",
      /\b(kind|channel|server|tool|scope|key|payload|args|agent|user|global)\b/g,
      "results-alice",
      "telegram",
      "send_message",
      "last_run_summary",
    ];
    expect(allowed(form!, hookIds)).toEqual([]);
    // Each kind shows its own fields.
    const kind = form!.querySelector<HTMLSelectElement>("select")!;
    for (const value of ["mcp.call", "memory.set"]) {
      await act(async () => {
        const setter = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!;
        setter.call(kind, value);
        kind.dispatchEvent(new Event("change", { bubbles: true }));
      });
      await settle();
      expect(form!.querySelector("input")).not.toBeNull();
      expect(allowed(form!, hookIds)).toEqual([]);
    }
    expect(form!.querySelectorAll("select")).toHaveLength(2);
  });

  it("TestScheduleForms_PseudoLocaleLeavesNoEnglish", async () => {
    const create = await render(pseudo(<ScheduleCreateForm existingNames={[]} onClose={() => {}} onCreated={() => {}} />));
    // Placeholders that are example values: a schedule name, an email, tiers, a time zone, JSON.
    const examples = ["nightly-digest", "alice@example.com", "high | middle | low", "America/New_York", '{"jobs": "<bearer>"}'];
    expect(allowed(create, examples)).toEqual([]);
    act(() => root?.unmount());
    host?.remove();
    const fork = await render(pseudo(<ScheduleForkForm templateName="yaml-digest" onClose={() => {}} onForked={() => {}} />));
    expect(allowed(fork, [...examples, '{"jobs": "<bearer>", "slack": "<bearer>"}'])).toEqual([]);
  });

  it("TestTeamsView_PseudoLocaleLeavesNoEnglish", async () => {
    stubTeams();
    const el = await render(pseudo(withLayout(<TeamsView />)));
    expect(el.textContent).toContain("triage");
    expect(allowed(el, ["acme"])).toEqual([]);
    // Open the team: its editor, hooks panel, own definitions and diagram pane.
    const row = [...el.querySelectorAll<HTMLElement>("[role=treeitem]")].find(
      (x) => !x.querySelector("[role=treeitem]") && x.textContent?.includes("triage"),
    );
    await act(async () => (row!.firstElementChild as HTMLElement).click());
    await settle();
    expect(el.querySelector(".teams-editor-col")).not.toBeNull();
    // The editor holds the team's JSON (data). "draft (agent)" names a state
    // and its handler kind; run_end is a hook event's wire name.
    const editor = el.querySelector<HTMLTextAreaElement>(".teams-editor-plain");
    expect(allowed(el, ["acme", editor?.value ?? "", "draft (agent)", "run_end", "formal"])).toEqual([]);
    // The teams page with its editor and diagram is the heaviest render here:
    // it takes ~2 s locally and over 5 s on a busy CI runner, past vitest's
    // default timeout. A timed-out render also leaks into the tests after it.
  }, 20_000);

  it("TestTeamWalkView_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(pseudo(<TeamWalkView {...walkProps()} />));
    expect(el.querySelector(".team-walk-member")).not.toBeNull();
    // The interrupt's question is the server's own text.
    expect(allowed(el, [/breakpoint: paused before dispatching state "draft" \(2 of 3 runs pending\)/g, "run_walk"])).toEqual(
      [],
    );
    // As heavy as the teams page above on a busy CI runner: it timed out at
    // vitest's 5 s default there and took the six tests after it down with it.
  }, 20_000);

  it("TestTeamPanels_PseudoLocaleLeavesNoEnglish", async () => {
    const el = await render(
      pseudo(
        <>
          <TeamCheckPanel
            result={{
              valid: false,
              runnable: false,
              matches: false,
              checked_as: "fork",
              issues: [{ severity: "refused", path: "states[0]", detail: "no such agent" }],
            } as never}
            onClose={() => {}}
          />
          <TeamOwnDefinitionsPanel editorText={JSON.stringify(teamDef)} setEditorText={() => {}} team="triage" tenant="acme" disabled={false} />
          <TeamRunVars fields={[{ name: "tone", defaultValue: "formal" }]} values={{ tone: "" }} disabled={false} onChange={() => {}} />
        </>,
      ),
    );
    // "fork" is the check's wire value; "no such agent" is the server's detail;
    // formal is the variable's default value.
    expect(allowed(el, ["fork", "no such agent", "formal"])).toEqual([]);
  });

  it("TestTeamRunModal_PseudoLocaleLeavesNoEnglish", async () => {
    stubTeams();
    const el = await render(
      pseudo(<TeamRunModal team={{ name: "triage", version_count: 1, latest_version: 1, active_def_id: "tdf_1" }} onClose={() => {}} />),
    );
    expect(el.querySelector("textarea")).not.toBeNull();
    expect(allowed(el, ["formal"])).toEqual([]);
  });

  // RFC HM Amendment 5: the fonts panel with a stored font selected, its
  // versions and a face listed.
  it("TestFontsPanel_PseudoLocaleLeavesNoEnglish", async () => {
    const version = {
      def_id: "fnt_1", name: "acme-sans", version: 1, content_sha256: "x", created_at: "", retired: false,
      definition: { family: "Acme Sans", license: "OFL-1.1", faces: [{ weight: 400, style: "normal", sha256: "a".repeat(64), size: 4 }] },
    };
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        const answer =
          body.op === "list" && !body.name
            ? { names: [{ name: "acme-sans", version_count: 1, live_version_count: 1, latest_version: 1, active_def_id: "fnt_1", active_version: 1, last_updated: "" }], used_bytes: 1 << 20, limit_bytes: 32 << 20 }
            : body.op === "list"
              ? { name: body.name, versions: [version] }
              : { sha256: body.sha256, size: 4, data: "d09GMg==" };
        return new Response(JSON.stringify(answer), { status: 200 });
      }),
    );
    const el = await render(pseudo(<FontsPanel />));
    const item = [...el.querySelectorAll("button")].find((b) => b.textContent?.includes("acme-sans"))!;
    await act(async () => item.click());
    await settle();
    expect(el.querySelector(".fonts-face")).not.toBeNull();
    // The font's name, family, license and hash prefix are the operator's data.
    expect(allowed(el, ["acme-sans", "Acme Sans", "OFL-1.1", "aaaaaaaaaaaa", "U+0000-00FF", /^\d+$/])).toEqual([]);
  });

  it("TestAgentDetailPane_PseudoLocaleLeavesNoEnglish", async () => {
    stubRun();
    const el = await render(pseudo(<AgentDetailPane runId="run_1" ancestors={[]} />));
    expect(el.querySelector(".agent-header")).not.toBeNull();
    expect(allowed(el, ["boom", "hello", "a_1"])).toEqual([]);
  });

  it("TestAgentDetailTabs_PseudoLocaleLeavesNoEnglish", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url.startsWith("/v1/_memory/")) return json({ entries: [{ key: "k1", value: "v", updated_at: "2026-10-01T10:00:00Z" }] });
        if (url.startsWith("/v1/runs/run_1/interrupts")) {
          return json({
            interrupts: [
              { interrupt_id: "int_1", run_id: "run_1", kind: "question", status: "resolved", question: "ok?", answer: "yes", created_at: "2026-10-01T10:00:00Z", resolved_at: "2026-10-01T10:01:00Z" },
            ],
          });
        }
        if (url.startsWith("/v1/agents/writer/channels")) return json({ channels: [{ channel: "results", cursor: "cur_1", updated_at: "2026-10-01T10:00:00Z" }] });
        return new Response("404 page not found", { status: 404 });
      }),
    );
    const el = await render(
      pseudo(
        <>
          <MemoryTab agentName="writer" />
          <InterruptsTab runID="run_1" />
          <ChannelsTab agentName="writer" />
        </>,
      ),
    );
    expect(el.querySelector(".memory-entry")).not.toBeNull();
    // scope=agent / scope_id=… and run_id=… are the query's own keys; k1, results,
    // cur_1, question, resolved, yes and ok? are the server's data.
    expect(
      allowed(el, [/scope=agent/g, /\bscope_id=/g, /\brun_id=/g, "run_1", "k1", "results", "cur_1", "question", "resolved", "yes", "ok?", "int_1"]),
    ).toEqual([]);
  });
});

describe("durations and countdowns", () => {
  function Probe({ ms, secs }: { ms: number[]; secs: number[] }) {
    const duration = useDuration();
    const countdown = useCountdown();
    return <span>{[...ms.map(duration), ...secs.map(countdown)].join("|")}</span>;
  }

  it("TestDuration_KeepsTheRunHeaderShortForm", async () => {
    const el = await render(<Probe ms={[450, 1500, 123_000]} secs={[3_900, 65, 9, 0]} />);
    expect(el.textContent).toBe("450ms|1.5s|2m 3s|1h 05m|1m 05s|9s|expiring");
  });

  it("TestDuration_FollowsTheLanguage", async () => {
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <Probe ms={[1500]} secs={[65]} />
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toBe("1,5 с|1 хв 05 с");
  });
});

describe("the agents area in Ukrainian", () => {
  it("TestSchedulesView_RendersUkrainian", async () => {
    stubSchedules();
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        <SchedulesView />
      </LoomcycleI18nProvider>,
    );
    expect(el.textContent).toContain("Розклади");
    expect(el.textContent).toContain("Запустити зараз");
    expect(el.textContent).not.toContain("Run now");
  });
});
