import { describe, expect, it } from "vitest";
import type { HookDecisionEventInfo, TranscriptEvent } from "../api";
import { aclRemovedTools } from "../lib/aclAccess";
import { formatLine } from "./TerminalTranscript";

const row = (hd: HookDecisionEventInfo): TranscriptEvent => ({
  seq: 7,
  run_id: "run-1",
  ts_ns: 0,
  type: "hook_decision",
  event: { type: "hook_decision", hook_decision: hd },
});

describe("hook_decision rows", () => {
  it("summarizes a deny with its reason as a refusal", () => {
    const l = formatLine(row({
      hook: "ops/url-gate", phase: "pre", tool_use_id: "toolu_1", tool_name: "WebFetch",
      decision: "deny", reason: "host not on the list",
    }));
    expect(l.payload).toBe("⛨ ops/url-gate pre WebFetch — deny: host not on the list");
    expect(l.cls).toBe("tl-error");
    expect(l.collapsible).toBe(true);
  });

  it("summarizes a rewrite_input and shows the rewritten input pretty-printed when expanded", () => {
    const l = formatLine(row({
      hook: "ops/redact", phase: "pre", tool_use_id: "toolu_2", tool_name: "HTTP",
      decision: "rewrite_input", updated_input: { url: "https://example.test", headers: {} },
    }));
    expect(l.payload).toBe("⛨ ops/redact pre HTTP — rewrote the input");
    expect(l.cls).toBe("tl-tool");
    expect(l.full).toContain("tool: HTTP (toolu_2)");
    expect(l.full).toContain('updated_input:\n{\n  "url": "https://example.test",');
  });

  it("summarizes a hold as held for review in the interrupt style", () => {
    const l = formatLine(row({
      hook: "ops/review", phase: "agent_stop", decision: "hold", reason: "needs a second look",
    }));
    expect(l.payload).toBe("⛨ ops/review agent_stop — held for review: needs a second look");
    expect(l.cls).toBe("tl-interrupt");
  });

  it("summarizes a channel drop by its channel as a refusal", () => {
    const l = formatLine(row({
      hook: "ops/screen", phase: "channel_publish", channel: "inbox", message_id: "m-9",
      decision: "drop", reason: "spam",
    }));
    expect(l.payload).toBe("⛨ ops/screen channel_publish inbox — drop: spam");
    expect(l.cls).toBe("tl-error");
    expect(l.full).toContain("channel: inbox (message m-9)");
  });

  it("marks only a fail-closed outage as a refusal", () => {
    const closed = formatLine(row({
      hook: "ops/down", phase: "pre", tool_name: "HTTP", decision: "unavailable",
      fail_mode: "closed", reason: "the hook timed out",
    }));
    expect(closed.payload).toBe("⛨ ops/down pre HTTP — unavailable (fail closed): the hook timed out");
    expect(closed.cls).toBe("tl-error");
    const open = formatLine(row({
      hook: "ops/down", phase: "pre", tool_name: "HTTP", decision: "unavailable",
      fail_mode: "open", reason: "the hook timed out",
    }));
    expect(open.cls).toBe("tl-tool");
  });
});

describe("team_decision rows", () => {
  it("says which way the decision sent the walk, with the answer when expanded", () => {
    const l = formatLine({
      seq: 3, run_id: "walk-1", ts_ns: 0, type: "team_decision",
      event: {
        type: "team_decision",
        team_decision: {
          state: "triage", visit: 2, edge: "conditional:billing", next: "billing-desk",
          answer: { model: "decide", answers: { route: { type: "choice", choice: "billing" } } },
        },
      },
    });
    expect(l.payload).toBe("◆ triage decided conditional:billing → billing-desk");
    expect(l.collapsible).toBe(true);
    expect(l.full).toContain('"choice": "billing"');
  });
});

describe("team_progress rows", () => {
  const line = (team_progress: object) =>
    formatLine({ seq: 4, run_id: "walk-1", ts_ns: 0, type: "team_progress", event: { type: "team_progress", team_progress } as never });

  it("says which round a state is at and how much of each limit is used", () => {
    expect(line({
      state: "develop", visit: 3, iteration: 2, iteration_limit: 5,
      takes: [{ from: "review", on: "pushback:rework", to: "develop", taken: 1, max_takes: 3 }],
    }).payload).toBe("develop: round 2 of 5 · review → develop (pushback:rework) 1/3");
  });

  it("says when a used-up limit sent the walk to its end", () => {
    expect(line({ state: "done", limit: "transition" }).payload).toBe("reached done · sent here by a used-up limit");
  });
});

describe("team_step rows", () => {
  const line = (team_step: object) =>
    formatLine({ seq: 5, run_id: "walk-1", ts_ns: 0, type: "team_step", event: { type: "team_step", team_step } as never });

  it("says how the step ended and where the walk went", () => {
    expect(line({ state: "review", outcome: "done", edge: "pushback:rework", next: "develop" }).payload)
      .toBe("review: done · pushback:rework → develop");
    expect(line({ state: "review", outcome: "skipped", next: "done", limit: "state" }).payload)
      .toBe("review: skipped · → done · its limit is used up");
  });

  it("shows why a step failed, as an error", () => {
    const l = line({ state: "review", outcome: "failed", error: "provider down" });
    expect([l.cls, l.payload]).toEqual(["tl-error", "review: failed · provider down"]);
  });
});

describe("review_verdict rows", () => {
  it("says how the hold ended", () => {
    const line = (verdict: string) =>
      formatLine({ seq: 5, run_id: "r-1", ts_ns: 0, type: "review_verdict", event: { type: "review_verdict", review_verdict: { verdict, round: 2, at: "" } } as never });
    expect(line("sent_back").payload).toBe("sent back with feedback (round 2)");
    expect(line("released").payload).toBe("released, review was turned off (round 2)");
  });
});

describe("admission rows", () => {
  const adm = (type: string, admission: { reason?: string; position?: number; wait_ms?: number }) =>
    formatLine({ seq: 1, run_id: "run-1", ts_ns: 0, type, event: { type, admission } });

  it("says a run over its user's cap waits on that cap, with its place", () => {
    expect(adm("queued", { reason: "walk_limit", position: 2 }).payload).toContain("walk group");
    expect(adm("queued", { reason: "user_cap", position: 2 }).payload)
      .toBe("queued — waiting on your run cap, position 2");
  });

  it("says a run with every slot taken waits for a slot, with its place", () => {
    const l = adm("queued", { reason: "global_cap", position: 5 });
    expect(l.payload).toBe("queued — waiting for a run slot, position 5");
    expect(l.cls).toBe("tl-meta");
  });

  it("says how long an admitted run waited", () => {
    expect(adm("admitted", { wait_ms: 4200 }).payload).toBe("admitted after 4.2 s");
  });
});

describe("call admission rows", () => {
  const call = (type: string, admission: { reason?: string; position?: number; wait_ms?: number; provider?: string; kind?: string }) =>
    formatLine({ seq: 1, run_id: "run-1", ts_ns: 0, type, event: { type, admission } });

  it("names the provider a model call waits on, and why", () => {
    expect(call("call_queued", { reason: "lane", position: 3, provider: "ollama-local", kind: "chat" }).payload)
      .toBe("model call queued on ollama-local — waiting for a slot, position 3");
    expect(call("call_queued", { reason: "models_in_flight", position: 1, provider: "ollama-local", kind: "chat" }).payload)
      .toBe("model call queued on ollama-local — waiting for its model to load, position 1");
  });

  it("says how long a model call waited", () => {
    const l = call("call_admitted", { wait_ms: 1500, provider: "ollama-local", kind: "chat" });
    expect(l.payload).toBe("model call on ollama-local started after 1.5 s");
    expect(l.cls).toBe("tl-meta");
  });
});

describe("no-trace rows", () => {
  // A no-trace run stores each event as a marker: its user_input payload is
  // {type, retained:false, bytes}, not the prompt segments. Reading it as an
  // array threw and blanked the runs page.
  it("formats a user_input marker as an empty line instead of throwing", () => {
    const l = formatLine({
      seq: 8,
      run_id: "run-1",
      ts_ns: 0,
      type: "user_input",
      event: { type: "user_input" },
      payload: { type: "user_input", retained: false, bytes: 201 },
    });
    expect(l.kind.trim()).toBe("user_input");
    expect(l.payload).toBe("");
  });
});

describe("capability_inert rows", () => {
  const inert = (tool: string, gate: string, message?: string): TranscriptEvent => ({
    seq: 3,
    run_id: "run-1",
    ts_ns: 0,
    type: "capability_inert",
    event: { type: "capability_inert", capability_inert: { tool, gate, ...(message ? { message } : {}) } },
  });

  // The pane's notice already names the tool and why; the line is a short
  // marker in the stream rather than the raw event a second time.
  it("condenses a tool the caller's access rules withheld", () => {
    const l = formatLine(inert("Bash", "acl", "removed by the caller's access-control rules"));
    expect(l.payload).toBe("Bash withheld by your access rules");
    expect(l.cls).toBe("tl-meta");
    expect(l.payload).not.toContain("{");
  });

  // Not an access-control removal, and nothing else on the page says it.
  it("shows why an MCP server's tools could not be listed", () => {
    const ev = inert("mcp__jobs__*", "mcp_discovery", "the tools of MCP server jobs could not be listed at run start (timeout)");
    const l = formatLine(ev);
    expect(l.payload).toBe("the tools of MCP server jobs could not be listed at run start (timeout)");
    expect(l.cls).toBe("tl-meta");
    expect(aclRemovedTools([ev])).toEqual([]);
  });

  it("keeps the raw line for every other gate", () => {
    const l = formatLine(inert("AgentDef", "agent_def_scopes"));
    expect(l.payload).toContain('"gate":"agent_def_scopes"');
    expect(l.payload).toContain('"tool":"AgentDef"');
    expect(l.cls).toBe("tl-other");
  });
});

describe("context_evict rows", () => {
  const evict = (info: NonNullable<TranscriptEvent["event"]["context_evict"]>): TranscriptEvent => ({
    seq: 9,
    run_id: "run-1",
    ts_ns: 0,
    type: "context_evict",
    event: { type: "context_evict", context_evict: info },
  });

  it("says how many results were evicted, the characters freed and the reason", () => {
    const l = formatLine(evict({
      phase: "applied", tool_use_ids: ["t1", "t2", "t3"], reason: "no longer needed", freed_chars: 12345,
    }));
    expect(l.payload).toBe("✂ evicted 3 tool results (−12,345 chars): no longer needed");
    expect(l.cls).toBe("tl-meta");
  });

  it("leaves out the size and the reason when the event carries neither", () => {
    const l = formatLine(evict({ phase: "applied", tool_use_ids: ["t1"] }));
    expect(l.payload).toBe("✂ evicted 1 tool result");
  });

  it("shows a request as a line of its own", () => {
    const l = formatLine(evict({ phase: "requested", tool_use_ids: ["t1", "t2"], reason: "done with it" }));
    expect(l.payload).toBe("eviction of 2 tool results requested: done with it");
    expect(l.cls).toBe("tl-meta");
  });
});
