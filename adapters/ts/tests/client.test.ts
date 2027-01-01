/**
 * LoomcycleClient method-level tests. One block per method group;
 * each block asserts (a) the request URL + headers + body are
 * correct, (b) the response is unwrapped into the documented
 * surface shape.
 *
 * The fetch mock is supplied via constructor; no global fetch
 * monkey-patching. Auth header is asserted on the first test in
 * each block (consistent across methods).
 */

import { describe, expect, it } from "vitest";
import {
  errorResponse,
  jsonResponse,
  makeClient,
  noContentResponse,
  sseResponse,
} from "./helpers.js";

describe("runStreaming", () => {
  it("POSTs to /v1/runs with bearer + SSE Accept + yields parsed events", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse([
        'event: started\ndata: {"type":"started"}\n\n',
        'event: text\ndata: {"type":"text","text":"hi"}\n\n',
        'event: done\ndata: {"type":"done","stop_reason":"end_turn"}\n\n',
      ]),
    ]);

    const events = [];
    for await (const ev of client.runStreaming({
      agent: "qa-agent",
      segments: [{ role: "user", content: [{ type: "trusted-text", text: "hi" }] }],
      tools: ["Read"],
    })) {
      events.push(ev);
    }

    expect(events.length).toBe(3);
    expect(events[0]!.type).toBe("started");
    expect(events[2]!.stop_reason).toBe("end_turn");

    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/runs");
    expect(call[1]!.method).toBe("POST");
    const headers = call[1]!.headers as Record<string, string>;
    expect(headers["Authorization"]).toBe("Bearer test-bearer");
    expect(headers["Accept"]).toBe("text/event-stream, application/json");
    const body = JSON.parse(call[1]!.body as string);
    expect(body).toEqual({
      agent: "qa-agent",
      segments: [{ role: "user", content: [{ type: "trusted-text", text: "hi" }] }],
      tools: ["Read"],
    });
  });

  it("serializes an image content block (RFC AT) through to the request body", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done","stop_reason":"end_turn"}\n\n']),
    ]);

    const b64 = "iVBORw0KGgo=";
    for await (const _ of client.runStreaming({
      agent: "vision-agent",
      segments: [
        {
          role: "user",
          content: [
            { type: "trusted-text", text: "what is this" },
            { type: "image", media_type: "image/png", data: b64 },
          ],
        },
      ],
    })) {
      // drain
    }

    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body.segments[0].content[1]).toEqual({
      type: "image",
      media_type: "image/png",
      data: b64,
    });
  });

  it("throws AuthError on 401 before yielding any events", async () => {
    const { AuthError } = await import("../src/errors.js");
    const { client } = makeClient([errorResponse(401, "invalid token")]);
    let caught: unknown;
    try {
      for await (const _ of client.runStreaming({ agent: "x", segments: [] })) {
        // unreachable
      }
    } catch (e) {
      caught = e;
    }
    expect(caught).toBeInstanceOf(AuthError);
    expect((caught as { status: number }).status).toBe(401);
  });

  it("throws BackpressureError on 429", async () => {
    const { BackpressureError } = await import("../src/errors.js");
    const { client } = makeClient([errorResponse(429, "queue full")]);
    let caught: unknown;
    try {
      for await (const _ of client.runStreaming({ agent: "x", segments: [] })) {}
    } catch (e) {
      caught = e;
    }
    expect(caught).toBeInstanceOf(BackpressureError);
  });

  it("forwards the v0.4+/v0.8.x wire fields when set", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({
      agent: "qa",
      segments: [],
      allowedHosts: ["example.com"],
      webSearchFilter: "drop",
      sessionId: "s1",
      tenantId: "t1",
      userId: "u1",
      agentId: "a1",
      userTier: "high",
      userBearer: "user-token-xyz",
    })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body).toEqual({
      agent: "qa",
      segments: [],
      allowed_hosts: ["example.com"],
      web_search_filter: "drop",
      session_id: "s1",
      tenant_id: "t1",
      user_id: "u1",
      agent_id: "a1",
      user_tier: "high",
      user_bearer: "user-token-xyz",
    });
  });

  // v1.x RFC F per-tool credentials map.
  it("forwards user_credentials when set", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({
      agent: "qa",
      segments: [],
      userCredentials: {
        jobs: "jobs-bearer",
        slack: "xoxb-slack",
        telegram: "tg-token",
      },
    })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body.user_credentials).toEqual({
      jobs: "jobs-bearer",
      slack: "xoxb-slack",
      telegram: "tg-token",
    });
  });

  it("forwards run_timeout_seconds when set, omits it when undefined", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({
      agent: "research-batch",
      segments: [],
      runTimeoutSeconds: 1800,
    })) {}
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string).run_timeout_seconds).toBe(1800);

    for await (const _ of client.runStreaming({ agent: "x", segments: [] })) {}
    expect("run_timeout_seconds" in JSON.parse(fetchMock.mock.calls[1]![1]!.body as string)).toBe(false);
  });

  it("forwards metadata when set, omits it when undefined (v0.21.0)", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({
      agent: "reviewer",
      segments: [],
      metadata: { repo: "acme/app", policy: "strict", skills: ["go", "security"] },
    })) {}
    const withMeta = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(withMeta.metadata).toEqual({
      repo: "acme/app",
      policy: "strict",
      skills: ["go", "security"],
    });

    for await (const _ of client.runStreaming({ agent: "reviewer", segments: [] })) {}
    const noMeta = JSON.parse(fetchMock.mock.calls[1]![1]!.body as string);
    expect("metadata" in noMeta).toBe(false);
  });

  it("forwards parent_context when set (v0.12.x tracking lineage)", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({
      agent: "cv-batch-adapter",
      segments: [],
      parentContext: {
        root_agent_run_id: "run_abc",
        function_key: "cv-batch",
        tier_at_run: "pro",
      },
    })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body.parent_context).toEqual({
      root_agent_run_id: "run_abc",
      function_key: "cv-batch",
      tier_at_run: "pro",
    });
  });

  it("forwards idempotency_key and surfaces deduplicated on the agent frame", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse([
        'event: agent\ndata: {"agent_id":"a_1","run_id":"r_1","session_id":"s_1","deduplicated":true}\n\n',
        'event: done\ndata: {"type":"done"}\n\n',
      ]),
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    const events = [];
    for await (const ev of client.runStreaming({
      agent: "judge",
      segments: [],
      idempotencyKey: "ccq-score:c1:abc",
    })) {
      events.push(ev);
    }
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body.idempotency_key).toBe("ccq-score:c1:abc");
    const agent = events.find((e) => e.type === "agent");
    expect(agent?.run_id).toBe("r_1");
    expect(agent?.deduplicated).toBe(true);

    for await (const _ of client.runStreaming({ agent: "judge", segments: [] })) {}
    const without = JSON.parse(fetchMock.mock.calls[1]![1]!.body as string);
    expect("idempotency_key" in without).toBe(false);
  });

  it("forwards retention when set and omits it otherwise", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({ agent: "judge", segments: [], retention: "none" })) {}
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string).retention).toBe("none");
    for await (const _ of client.runStreaming({ agent: "judge", segments: [] })) {}
    expect("retention" in JSON.parse(fetchMock.mock.calls[1]![1]!.body as string)).toBe(false);
  });

  it("forwards max_wall_seconds when set and omits it otherwise", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({ agent: "judge", segments: [], maxWallSeconds: 60 })) {}
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string).max_wall_seconds).toBe(60);
    for await (const _ of client.runStreaming({ agent: "judge", segments: [] })) {}
    expect("max_wall_seconds" in JSON.parse(fetchMock.mock.calls[1]![1]!.body as string)).toBe(false);
  });

  it("forwards admission when set and omits it otherwise", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({ agent: "judge", segments: [], admission: "reject" })) {}
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string).admission).toBe("reject");
    for await (const _ of client.runStreaming({ agent: "judge", segments: [] })) {}
    expect("admission" in JSON.parse(fetchMock.mock.calls[1]![1]!.body as string)).toBe(false);
  });

  it("yields queued / admitted frames with their admission payload", async () => {
    const { client } = makeClient([
      sseResponse([
        'event: queued\ndata: {"type":"queued","admission":{"reason":"user_cap","position":2}}\n\n',
        'event: admitted\ndata: {"type":"admitted","admission":{"wait_ms":1500}}\n\n',
        'event: done\ndata: {"type":"done"}\n\n',
      ]),
    ]);
    const events = [];
    for await (const ev of client.runStreaming({ agent: "judge", segments: [] })) events.push(ev);
    expect(events[0]!.type).toBe("queued");
    expect(events[0]!.admission).toEqual({ reason: "user_cap", position: 2 });
    expect(events[1]!.type).toBe("admitted");
    expect(events[1]!.admission?.wait_ms).toBe(1500);
  });

  it("omits parent_context when undefined (back-compat)", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({ agent: "qa", segments: [] })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect("parent_context" in body).toBe(false);
  });

  // omitted-when-undefined contract: existing callers see no wire shape change.
  it("omits user_credentials when undefined (no shape change for v0.8.x callers)", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({
      agent: "qa",
      segments: [],
      userBearer: "legacy-bearer",
    })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect("user_credentials" in body).toBe(false);
    expect(body.user_bearer).toBe("legacy-bearer");
  });

  it("omits allowed_hosts when null (pass-through semantics)", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({
      agent: "qa",
      segments: [],
      allowedHosts: null,
    })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect("allowed_hosts" in body).toBe(false);
  });

  it("sends allowed_hosts: [] for deny-all", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.runStreaming({
      agent: "qa",
      segments: [],
      allowedHosts: [],
    })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body.allowed_hosts).toEqual([]);
  });

  it("parses retry / host_widened / session / agent side-channel events", async () => {
    const { client } = makeClient([
      sseResponse([
        'event: started\ndata: {"type":"started"}\n\n',
        'event: retry\ndata: {"type":"retry","retry":{"provider":"anthropic","attempt":1,"wait_ms":2000,"reason":"retry-after header","discards_attempt":true}}\n\n',
        // sendRaw side-channel: JSON payload has NO `type` field; parser
        // backfills it from the SSE event name.
        'event: session\ndata: {"text":"s-123"}\n\n',
        'event: agent\ndata: {"agent_id":"a-1","run_id":"r-1","session_id":"s-123","parent_agent_id":null}\n\n',
        'event: host_widened\ndata: {"type":"host_widened","host_widening":{"tool_call_id":"tc1","tool_name":"WebFetch","url":"https://x.com/a","hook_owner":"jobs","hook_name":"narrow","hosts_added":["x.com"]}}\n\n',
        'event: done\ndata: {"type":"done"}\n\n',
      ]),
    ]);
    const events = [];
    for await (const ev of client.runStreaming({ agent: "qa", segments: [] })) {
      events.push(ev);
    }
    expect(events.map((e) => e.type)).toEqual([
      "started",
      "retry",
      "session",
      "agent",
      "host_widened",
      "done",
    ]);
    expect(events[1]!.retry?.provider).toBe("anthropic");
    expect(events[1]!.retry?.wait_ms).toBe(2000);
    expect(events[1]!.retry?.discards_attempt).toBe(true);
    expect(events[2]!.text).toBe("s-123");
    expect(events[3]!.agent_id).toBe("a-1");
    expect(events[3]!.parent_agent_id).toBeNull();
    expect(events[4]!.host_widening?.hosts_added).toEqual(["x.com"]);
  });
});

describe("continueSession", () => {
  it("POSTs to /v1/sessions/{id}/messages with body shape", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: text\ndata: {"type":"text","text":"hi"}\n\n']),
    ]);
    const events = [];
    for await (const ev of client.continueSession({
      sessionId: "sess-1",
      segments: [{ role: "user", content: [{ type: "trusted-text", text: "again" }] }],
    })) {
      events.push(ev);
    }
    expect(events.length).toBe(1);
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/sessions/sess-1/messages",
    );
  });

  it("encodes session_id in the URL path", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse([]),
    ]);
    const it = client.continueSession({
      sessionId: "sess with spaces",
      segments: [],
    });
    await it[Symbol.asyncIterator]().next();
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/sessions/sess%20with%20spaces/messages",
    );
  });

  it("forwards continuation-side wire fields when set", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.continueSession({
      sessionId: "s1",
      segments: [],
      allowedHosts: ["a.com", "b.com"],
      webSearchFilter: "keep",
      agentId: "a2",
      userTier: "free",
      userBearer: "cont-token",
    })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body).toEqual({
      segments: [],
      allowed_hosts: ["a.com", "b.com"],
      web_search_filter: "keep",
      agent_id: "a2",
      user_tier: "free",
      user_bearer: "cont-token",
    });
  });

  // v1.x RFC F per-tool credentials map on continuations — mirrors
  // the runStreaming test above; ensures no future refactor accidentally
  // drops the field from one path while keeping the other.
  it("forwards user_credentials on continueSession when set", async () => {
    const { client, fetchMock } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    for await (const _ of client.continueSession({
      sessionId: "s1",
      segments: [],
      userCredentials: {
        jobs: "jobs-bearer",
        slack: "xoxb-slack",
      },
    })) {}
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body.user_credentials).toEqual({
      jobs: "jobs-bearer",
      slack: "xoxb-slack",
    });
  });
});

describe("getAgent / cancelAgent / listUserAgents", () => {
  it("getAgent GETs /v1/agents/{id} and returns the parsed body", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        agent_id: "a1",
        run_id: "r1",
        session_id: "s1",
        agent: "qa",
        parent_agent_id: null,
        user_id: "u1",
        status: "running",
        started_at: "2026-05-19T00:00:00Z",
        completed_at: null,
        stop_reason: null,
        error: null,
        usage: { input_tokens: 100, output_tokens: 50 },
        last_heartbeat_at: null,
        live: true,
      }),
    ]);

    const agent = await client.getAgent("a1");
    expect(agent.agent_id).toBe("a1");
    expect(agent.status).toBe("running");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/agents/a1",
    );
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("getAgent throws AgentNotFoundError on 404", async () => {
    const { AgentNotFoundError } = await import("../src/errors.js");
    const { client } = makeClient([
      errorResponse(404, "no run found for agent_id"),
    ]);
    await expect(client.getAgent("a-missing")).rejects.toBeInstanceOf(
      AgentNotFoundError,
    );
  });

  it("getRun GETs /v1/runs/{run_id} and returns the parsed body", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        agent_id: "team:triage",
        run_id: "r_walk_1",
        session_id: "s1",
        agent: "team:triage",
        user_id: "u1",
        status: "running",
        started_at: "2026-09-29T00:00:00Z",
        usage: { input_tokens: 0, output_tokens: 0 },
        live: true,
        awaited_state: "review",
      }),
    ]);

    const run = await client.getRun("r_walk_1");
    expect(run.run_id).toBe("r_walk_1");
    expect(run.agent_id).toBe("team:triage");
    expect(run.awaited_state).toBe("review");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/runs/r_walk_1",
    );
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("getRun throws NotFoundError on 404", async () => {
    const { NotFoundError } = await import("../src/errors.js");
    const { client } = makeClient([
      errorResponse(404, "no run found for run_id"),
    ]);
    await expect(client.getRun("r_missing")).rejects.toBeInstanceOf(
      NotFoundError,
    );
  });

  it("listWalkRuns GETs /v1/runs with walk_id, limit and cursor and returns the page", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        agents: [
          { agent_id: "team:triage", run_id: "r_walk", session_id: "s1", agent: "team:triage", status: "running", started_at: "2026-09-29T00:00:00Z", live: true },
          { agent_id: "writer", run_id: "r_member", session_id: "s2", agent: "writer", status: "running", started_at: "2026-09-29T00:00:01Z", awaited_state: "channel", awaited_on: "findings" },
        ],
        next_cursor: "run_0000000000000001_r_member",
      }),
    ]);

    const page = await client.listWalkRuns("r_walk", { limit: 2, cursor: "run_0000000000000000_r_a" });
    expect(page.agents.map((a) => a.run_id)).toEqual(["r_walk", "r_member"]);
    expect(page.agents[1]!.awaited_state).toBe("channel");
    expect(page.next_cursor).toBe("run_0000000000000001_r_member");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/runs?walk_id=r_walk&limit=2&cursor=run_0000000000000000_r_a",
    );
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("listChildRuns GETs /v1/runs with parent_run_id, limit and cursor and returns the page", async () => {
    const { NotFoundError } = await import("../src/errors.js");
    const { client, fetchMock } = makeClient([
      jsonResponse({
        agents: [
          { agent_id: "helper", run_id: "r_child", parent_run_id: "r_parent", session_id: "s2", agent: "helper", status: "completed", started_at: "2026-10-11T00:00:01Z" },
        ],
        next_cursor: "run_0000000000000001_r_child",
      }),
      jsonResponse({ agents: [], next_cursor: "" }),
      errorResponse(404, "no run found for parent_run_id r_missing"),
    ]);

    const page = await client.listChildRuns("r_parent", { limit: 1, cursor: "run_0000000000000000_r_a" });
    expect(page.agents.map((a) => [a.run_id, a.parent_run_id, a.status])).toEqual([["r_child", "r_parent", "completed"]]);
    expect(page.next_cursor).toBe("run_0000000000000001_r_child");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/runs?parent_run_id=r_parent&limit=1&cursor=run_0000000000000000_r_a",
    );
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");

    expect(await client.listChildRuns("r_parent")).toEqual({ agents: [], next_cursor: "" });
    expect(fetchMock.mock.calls[1]![0]).toBe("http://test-loomcycle:8787/v1/runs?parent_run_id=r_parent");
    await expect(client.listChildRuns("r_missing")).rejects.toBeInstanceOf(NotFoundError);
  });

  it("listWalks repeats label and status, and returns the page", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        walks: [{ agent_id: "team:dev", run_id: "r_w", session_id: "s", agent: "team:dev", status: "completed", started_at: "2026-12-25T00:00:01Z", team: "dev", terminal: "done", parent_context: { labels: { project: "p:1" } } }],
        next_cursor: "run_1_r_w",
      }),
      jsonResponse({ next_cursor: "" }),
    ]);
    const page = await client.listWalks({ labels: { project: "p:1", item: "7" }, team: "dev", boardChunkId: "c1", boardScope: "tenant", status: ["running", "completed"], limit: 5, cursor: "run_2_r_x" });
    expect(page.walks.map((w) => [w.run_id, w.team, w.terminal, w.parent_context?.labels])).toEqual([["r_w", "dev", "done", { project: "p:1" }]]);
    expect(page.next_cursor).toBe("run_1_r_w");
    const url = new URL(fetchMock.mock.calls[0]![0] as string);
    expect(url.pathname).toBe("/v1/walks");
    expect(url.searchParams.getAll("label")).toEqual(["project:p:1", "item:7"]);
    expect(url.searchParams.getAll("status")).toEqual(["running", "completed"]);
    expect([url.searchParams.get("team"), url.searchParams.get("limit"), url.searchParams.get("cursor")]).toEqual(["dev", "5", "run_2_r_x"]);

    expect([url.searchParams.get("board_chunk_id"), url.searchParams.get("board_scope")]).toEqual(["c1", "tenant"]);

    expect(await client.listWalks({ status: "failed" })).toEqual({ walks: [], next_cursor: "" });
    expect(fetchMock.mock.calls[1]![0]).toBe("http://test-loomcycle:8787/v1/walks?status=failed");
  });

  it("streamWalks sends its filter and yields the open, event and gap frames", async () => {
    const sse = [
      ["stream_open", { filter_labels: { project: "p:1" }, filter_team: "dev", walks_only: true, keepalive_interval: 25 }],
      ["run_state", { run_id: "r_w", status: "running", needs_person: { count: 0 } }],
      ["stream_gap", { lost: 3 }],
    ].map(([e, d]) => `event: ${e as string}\ndata: ${JSON.stringify(d)}\n\n`).join("");
    const { client, fetchMock } = makeClient([
      () => new Response(sse, { status: 200, headers: { "Content-Type": "text/event-stream" } }),
      () => new Response("", { status: 200 }),
    ]);
    const items = [];
    for await (const item of client.streamWalks({ labels: { project: "p:1" }, team: "dev", walksOnly: true })) items.push(item);
    expect(items.map((i) => i.kind)).toEqual(["open", "event", "gap"]);
    expect(items[1]).toMatchObject({ payload: { run_id: "r_w", needs_person: { count: 0 } } });
    expect(items[2]).toEqual({ kind: "gap", payload: { lost: 3 } });
    const url = new URL(fetchMock.mock.calls[0]![0] as string);
    expect([url.pathname, url.search]).toEqual(["/v1/walks/stream", "?label=project%3Ap%3A1&team=dev&walks_only=true"]);

    for await (const item of client.streamUserRunStates("u", { labels: { project: "p1" } })) void item;
    expect(fetchMock.mock.calls[1]![0]).toBe("http://test-loomcycle:8787/v1/users/u/agents/stream?label=project%3Ap1");
  });

  it("runTeam sends labels", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ run_id: "r_w", status: "running" })]);
    await client.runTeam({ name: "dev", input: "go", mode: "detach", labels: { project: "p1" } });
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string).labels).toEqual({ project: "p1" });
  });

  it("runTeam sends parentContext", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ run_id: "r_w", status: "running" })]);
    await client.runTeam({ name: "dev", input: "go", mode: "detach", parentContext: { function_key: "app:a" } });
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string).parent_context).toEqual({ function_key: "app:a" });
  });

  it("listWalkRuns sends only walk_id by default and throws NotFoundError on 404", async () => {
    const { NotFoundError } = await import("../src/errors.js");
    const { client, fetchMock } = makeClient([
      jsonResponse({ agents: [], next_cursor: "" }),
      errorResponse(404, "no walk found for walk_id r_missing"),
    ]);
    expect(await client.listWalkRuns("r_walk")).toEqual({ agents: [], next_cursor: "" });
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/runs?walk_id=r_walk");
    await expect(client.listWalkRuns("r_missing")).rejects.toBeInstanceOf(NotFoundError);
  });

  it("cancelAgent POSTs reason + returns cancelledCount", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ cancelled_count: 3 }),
    ]);
    const result = await client.cancelAgent("a1", { reason: "user requested" });
    expect(result.cancelledCount).toBe(3);
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body).toEqual({ reason: "user requested" });
  });

  it("listUserAgents filters by status query param", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ agents: [] }),
    ]);
    await client.listUserAgents("u1", { status: "running" });
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/u1/agents?status=running",
    );
  });

  it("listUserAgents threads the tenant focus into ?tenant= (RFC L)", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ agents: [] })]);
    await client.listUserAgents("u1", { status: "running", tenant: "acme" });
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/u1/agents?status=running&tenant=acme",
    );
  });

  it("listUserAgents sends several statuses and awaited states as repeated params", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ agents: [] }),
      jsonResponse({ agents: [] }),
    ]);
    await client.listUserAgents("u1", { status: ["completed", "failed"] });
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/u1/agents?status=completed&status=failed",
    );
    await client.listUserAgents("u1", { status: "running", awaitedState: ["review", "input"] });
    expect(fetchMock.mock.calls[1]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/u1/agents?status=running&awaited_state=review&awaited_state=input",
    );
  });

  it("listUserAgents carries truncated from an awaited-state scan, and only then", async () => {
    const row = { agent_id: "a1", run_id: "r1", session_id: "s1", agent: "x", parent_agent_id: "p", status: "running", started_at: "2026-05-22T00:00:00Z", awaited_state: "review" };
    const { client, fetchMock } = makeClient([
      jsonResponse({ agents: [row], truncated: true }),
      jsonResponse({ agents: [row], truncated: true }),
      jsonResponse({ agents: [row] }),
    ]);
    const cut = await client.listUserAgents("u1", { awaitedState: "review" });
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/u1/agents?awaited_state=review",
    );
    expect(cut.length).toBe(1);
    expect(cut.truncated).toBe(true);
    // The client-side parent filter keeps the flag.
    const narrowed = await client.listUserAgents("u1", { awaitedState: "review", parentAgentId: "p" });
    expect(narrowed.truncated).toBe(true);
    const whole = await client.listUserAgents("u1", { awaitedState: "review" });
    expect(whole.truncated).toBeUndefined();
  });
});

describe("getTranscript / health / listUsers", () => {
  it("getTranscript GETs /v1/sessions/{id}/transcript", async () => {
    const { client } = makeClient([
      jsonResponse({
        session: { id: "s1", user_id: "u1", agent: "qa", created_at: "2026-05-19T00:00:00Z" },
        events: [],
      }),
    ]);
    const t = await client.getTranscript("s1");
    expect(t.session.id).toBe("s1");
    expect(t.events).toEqual([]);
  });

  it("health hits /healthz (no /v1 prefix)", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ ok: true, commit: "abc", built: "2026-05-19", uptime_seconds: 42 }),
    ]);
    const h = await client.health();
    expect(h.ok).toBe(true);
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/healthz");
  });

  it("listUsers returns the users array shape", async () => {
    const { client } = makeClient([
      jsonResponse({
        users: [
          { user_id: "u1", running_count: 1, total_count: 5, last_started_at: "2026-05-19T00:00:00Z" },
        ],
      }),
    ]);
    const r = await client.listUsers();
    expect(r.users.length).toBe(1);
    expect(r.users[0]!.user_id).toBe("u1");
  });

  it("listUsers threads the tenant focus into ?tenant= (RFC L)", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ users: [] })]);
    await client.listUsers({ tenant: "acme" });
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_users?tenant=acme",
    );
  });

  it("whoami GETs /v1/_me and returns the principal (RFC L)", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        tenant_id: "acme",
        subject: "alice",
        scopes: ["runs:create"],
        is_admin: false,
        legacy: false,
      }),
    ]);
    const me = await client.whoami();
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_me");
    expect(me.tenant_id).toBe("acme");
    expect(me.is_admin).toBe(false);
  });
});

describe("pauseRuntime / resumeRuntime / getRuntimeState", () => {
  it("pauseRuntime POSTs /v1/_pause with optional timeout_ms", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        state: "paused",
        duration_ms: 42,
        force_cancelled_count: 0, // always 0: pause cancels no tool call
        paused_runs_count: 2,
      }),
    ]);
    const r = await client.pauseRuntime({ timeoutMs: 5000 });
    expect(r.state).toBe("paused");
    expect(r.paused_runs_count).toBe(2);
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body).toEqual({ timeout_ms: 5000 });
  });

  it("pauseRuntime without timeoutMs sends no body", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ state: "paused", duration_ms: 0, force_cancelled_count: 0, paused_runs_count: 0 }),
    ]);
    await client.pauseRuntime();
    expect(fetchMock.mock.calls[0]![1]!.body).toBeUndefined();
  });

  it("pauseRuntime throws AlreadyPausingError on 409", async () => {
    const { AlreadyPausingError } = await import("../src/errors.js");
    const { client } = makeClient([
      errorResponse(409, "already_pausing: runtime is already paused"),
    ]);
    await expect(client.pauseRuntime()).rejects.toBeInstanceOf(AlreadyPausingError);
  });

  it("pauseRuntime throws PauseNotConfiguredError on 503", async () => {
    const { PauseNotConfiguredError, UnavailableError } = await import(
      "../src/errors.js"
    );
    const { client } = makeClient([
      errorResponse(503, "pause manager not configured on this server"),
    ]);
    let caught: unknown;
    try {
      await client.pauseRuntime();
    } catch (e) {
      caught = e;
    }
    expect(caught).toBeInstanceOf(PauseNotConfiguredError);
    // back-compat: PauseNotConfiguredError is-a UnavailableError
    expect(caught).toBeInstanceOf(UnavailableError);
  });

  it("resumeRuntime throws NotPausedError on 409", async () => {
    const { NotPausedError } = await import("../src/errors.js");
    const { client } = makeClient([
      errorResponse(409, "not_paused: runtime is not paused"),
    ]);
    await expect(client.resumeRuntime()).rejects.toBeInstanceOf(NotPausedError);
  });

  it("getRuntimeState GETs /v1/_state", async () => {
    const { client } = makeClient([
      jsonResponse({ state: "paused", paused_runs_count: 3 }),
    ]);
    const s = await client.getRuntimeState();
    expect(s.state).toBe("paused");
    expect(s.paused_runs_count).toBe(3);
  });
});

describe("resolveProbe", () => {
  it("POSTs /v1/_resolve/probe with no body and returns the matrix", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        generated_at: "2026-06-01T00:00:00Z",
        providers: {
          mock: {
            excluded: false,
            reachable: true,
            models: { "mock-generic": { listed: true, stalled: false } },
            last_check: "2026-06-01T00:00:00Z",
          },
          openai: {
            excluded: true,
            reachable: false,
            models: {},
            last_check: "2026-06-01T00:00:00Z",
            last_error: "OPENAI_API_KEY not set",
          },
        },
      }),
    ]);
    const m = await client.resolveProbe();
    expect(fetchMock.mock.calls[0]![0]).toContain("/v1/_resolve/probe");
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("POST");
    expect(fetchMock.mock.calls[0]![1]!.body).toBeUndefined();
    expect(m.providers.mock!.reachable).toBe(true);
    expect(m.providers.mock!.models["mock-generic"]!.listed).toBe(true);
    expect(m.providers.openai!.excluded).toBe(true);
    expect(m.providers.openai!.last_error).toContain("OPENAI_API_KEY");
  });

  it("throws UnavailableError on 503 (no probe loop wired)", async () => {
    const { UnavailableError } = await import("../src/errors.js");
    const { client } = makeClient([
      errorResponse(503, "no probe loop wired; cannot trigger an immediate re-probe"),
    ]);
    await expect(client.resolveProbe()).rejects.toBeInstanceOf(UnavailableError);
  });
});

describe("snapshot lifecycle", () => {
  it("createSnapshot POSTs label + flags", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        id: "snap_abc",
        created_at: "2026-05-19T00:00:00Z",
        label: "before-deploy",
        schema_version: 1,
        byte_size: 1024,
      }),
    ]);
    const r = await client.createSnapshot({
      label: "before-deploy",
      includeHistory: true,
      includeHistorySince: "2026-05-01T00:00:00Z",
      maxBytes: 1048576,
    });
    expect(r.id).toBe("snap_abc");
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body).toEqual({
      label: "before-deploy",
      include_history: true,
      include_history_since: "2026-05-01T00:00:00Z",
      max_bytes: 1048576,
    });
  });

  it("createSnapshot throws SnapshotTooLargeError on 413", async () => {
    const { SnapshotTooLargeError } = await import("../src/errors.js");
    const { client } = makeClient([
      errorResponse(413, "snapshot exceeds size cap"),
    ]);
    await expect(client.createSnapshot()).rejects.toBeInstanceOf(
      SnapshotTooLargeError,
    );
  });

  it("listSnapshots GETs with limit + label_contains params", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ entries: [{ id: "snap_a", created_at: "x", schema_version: 1, byte_size: 1 }] }),
    ]);
    const r = await client.listSnapshots({ limit: 10, labelContains: "prod" });
    expect(r.length).toBe(1);
    expect(fetchMock.mock.calls[0]![0]).toContain("limit=10");
    expect(fetchMock.mock.calls[0]![0]).toContain("label_contains=prod");
  });

  it("getSnapshot returns the full envelope including json_content", async () => {
    const { client } = makeClient([
      jsonResponse({
        id: "snap_x",
        created_at: "x",
        schema_version: 1,
        byte_size: 100,
        json_content: { sections: { memory: { version: "1.0", entries: [] } } },
      }),
    ]);
    const env = await client.getSnapshot("snap_x");
    expect(env.id).toBe("snap_x");
    expect((env.json_content as { sections: unknown }).sections).toBeDefined();
  });

  it("getSnapshot throws SnapshotNotFoundError on 404", async () => {
    const { SnapshotNotFoundError } = await import("../src/errors.js");
    const { client } = makeClient([
      errorResponse(404, "no snapshot with id snap_nope"),
    ]);
    await expect(client.getSnapshot("snap_nope")).rejects.toBeInstanceOf(
      SnapshotNotFoundError,
    );
  });

  it("exportSnapshotURL returns the URL synchronously (no fetch)", () => {
    const { client, fetchMock } = makeClient([]);
    const url = client.exportSnapshotURL("snap_abc");
    expect(url).toBe("http://test-loomcycle:8787/v1/_snapshots/snap_abc/export");
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("restoreSnapshot with snapshotId posts to /v1/_snapshots/{id}/restore", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ memory_restored: 3, paused_runs_restored: 1 }),
    ]);
    const r = await client.restoreSnapshot({ snapshotId: "snap_xyz" });
    expect(r.memory_restored).toBe(3);
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_snapshots/snap_xyz/restore",
    );
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body).toEqual({});
  });

  it("restoreSnapshot returns the restored map with counters no typed field carries", async () => {
    const { client } = makeClient([
      jsonResponse({
        memory_restored: 3,
        restored: { memory: 3, hook_defs: 2, mcp_server_defs_activated: 1 },
      }),
    ]);
    const r = await client.restoreSnapshot({ snapshotId: "snap_xyz" });
    expect(r.restored?.hook_defs).toBe(2);
    expect(r.restored?.mcp_server_defs_activated).toBe(1);
  });

  it("restoreSnapshot returns the SQL Memory scopes that were not restored", async () => {
    const skipped = [
      { tenant: "t", scope: "user", scope_id: "u", reason: "rows_in_the_way", tables: [{ name: "documents", reason: "has_rows" }] },
    ];
    const { client } = makeClient([
      jsonResponse({ restored: { sqlmem_scopes_skipped: 1 }, sqlmem_skipped: skipped }),
    ]);
    const r = await client.restoreSnapshot({ snapshotId: "snap_xyz" });
    expect(r.sqlmem_skipped).toEqual(skipped);
  });

  it("restoreSnapshot reports the paused runs the server resumed", async () => {
    const { client } = makeClient([
      jsonResponse({ paused_runs_restored: 2, paused_runs_resumed: 1 }),
    ]);
    const r = await client.restoreSnapshot({ snapshotId: "snap_xyz" });
    expect(r.paused_runs_restored).toBe(2);
    expect(r.paused_runs_resumed).toBe(1);
  });

  it("createSnapshot returns the capture warnings", async () => {
    const warning = "mcp_server_defs x: headers.Authorization holds a literal value";
    const { client } = makeClient([
      jsonResponse({
        id: "snap_w",
        created_at: "2026-09-29T00:00:00Z",
        schema_version: 1,
        byte_size: 10,
        warnings: [warning],
      }),
    ]);
    const r = await client.createSnapshot();
    expect(r.warnings).toEqual([warning]);
  });

  it("restoreSnapshot with inline json uses 'inline' path segment + json body", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ memory_restored: 0 }),
    ]);
    const envelope = { schema_version: 1, sections: {} };
    await client.restoreSnapshot({ json: envelope, includeHistory: true });
    expect(fetchMock.mock.calls[0]![0]).toContain("/v1/_snapshots/inline/restore");
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body).toEqual({ include_history: true, json: envelope });
  });

  it("restoreSnapshot requires snapshotId or json (not both, not neither)", async () => {
    const { client } = makeClient([]);
    await expect(client.restoreSnapshot({})).rejects.toThrow(/snapshotId or json/);
    await expect(
      client.restoreSnapshot({ snapshotId: "x", json: {} }),
    ).rejects.toThrow(/only one/);
  });

  it("restoreSnapshot throws SnapshotVersionError on 422", async () => {
    const { SnapshotVersionError } = await import("../src/errors.js");
    const { client } = makeClient([
      errorResponse(422, "snapshot section version newer than reader supports"),
    ]);
    await expect(
      client.restoreSnapshot({ snapshotId: "x" }),
    ).rejects.toBeInstanceOf(SnapshotVersionError);
  });

  it("deleteSnapshot DELETEs and returns void on 204", async () => {
    const { client, fetchMock } = makeClient([noContentResponse()]);
    await client.deleteSnapshot("snap_x");
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("DELETE");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_snapshots/snap_x",
    );
  });
});

describe("memory admin", () => {
  it("listMemoryScopes GETs the scopes index", async () => {
    const { client } = makeClient([
      jsonResponse({ scopes: [{ name: "agent", description: "..." }] }),
    ]);
    const r = await client.listMemoryScopes();
    expect(r.scopes.length).toBe(1);
  });

  it("listMemoryEntries encodes prefix + limit", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ scope: "agent", scope_id: "a1", entries: [], truncated: false }),
    ]);
    await client.listMemoryEntries("agent", "a1", { prefix: "events/", limit: 50 });
    const url = fetchMock.mock.calls[0]![0];
    expect(url).toContain("/v1/_memory/scopes/agent/a1/keys");
    expect(url).toContain("prefix=events%2F");
    expect(url).toContain("limit=50");
  });

  it("getMemoryEntry encodes path segments", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ scope: "agent", scope_id: "a1", entry: { key: "k", value: 1, created_at: "x", updated_at: "x" } }),
    ]);
    await client.getMemoryEntry("agent", "a1", "events/2026");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_memory/scopes/agent/a1/keys/events%2F2026",
    );
  });
});

describe("interruption", () => {
  it("listUserInterrupts defaults to status=pending", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ interrupts: [], total: 0 }),
    ]);
    await client.listUserInterrupts("u1");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/u1/interrupts?status=pending",
    );
  });

  it("resolveInterrupt posts the kind+answer+resolvedBy body", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ ok: true })]);
    await client.resolveInterrupt("r1", "intr_xyz", {
      answer: "yes",
      resolvedBy: "operator-dashboard",
    });
    const url = fetchMock.mock.calls[0]![0];
    expect(url).toBe(
      "http://test-loomcycle:8787/v1/runs/r1/interrupts/intr_xyz/resolve",
    );
    const body = JSON.parse(fetchMock.mock.calls[0]![1]!.body as string);
    expect(body).toEqual({
      kind: "question",
      answer: "yes",
      resolved_by: "operator-dashboard",
    });
  });

  it("resolveInterrupt posts a typed answer to a team walk's pause, and no text one", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ ok: true })]);
    await client.resolveInterrupt("r1", "intr_xyz", { action: "release", count: 2 });
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      kind: "question",
      action: "release",
      count: 2,
      resolved_by: "client",
    });
  });

  // Regression: PR #141 review surfaced that 404 on the interrupt
  // routes had no test coverage. The new NotFoundError base ensures
  // an interrupt 404 (which doesn't mention "agent" in the body)
  // falls through to NotFoundError, not AgentNotFoundError.
  it("listRunInterrupts on 404 raises NotFoundError (not AgentNotFoundError)", async () => {
    const { client } = makeClient([errorResponse(404, "run not found")]);
    await expect(client.listRunInterrupts("missing-run")).rejects.toMatchObject({
      name: "NotFoundError",
      status: 404,
    });
  });

  it("resolveInterrupt on 404 raises NotFoundError when interrupt is unknown", async () => {
    const { client } = makeClient([
      errorResponse(404, "interrupt not found"),
    ]);
    await expect(
      client.resolveInterrupt("r1", "intr_gone", { answer: "yes" }),
    ).rejects.toMatchObject({ name: "NotFoundError", status: 404 });
  });
});

describe("v0.9.x n8n RFC Phase 0 — listChannels + streamUserRunStates", () => {
  it("listChannels GETs /v1/_channels and returns the envelope", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        channels: [
          {
            name: "_system/alarms",
            scope: "global",
            semantic: "broadcast",
            publisher: "system",
            message_count: 4,
            oldest_visible_at: "2026-05-20T10:00:00Z",
            newest_visible_at: "2026-05-21T15:30:00Z",
          },
          { name: "scratch", message_count: 0 },
        ],
      }),
    ]);
    const resp = await client.listChannels();
    expect(resp.channels).toHaveLength(2);
    expect(resp.channels[0]?.name).toBe("_system/alarms");
    expect(resp.channels[0]?.message_count).toBe(4);
    expect(resp.channels[1]?.message_count).toBe(0);
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_channels",
    );
    expect((fetchMock.mock.calls[0]![1]!.headers as Record<string, string>).Authorization).toBe(
      "Bearer test-bearer",
    );
  });

  it("streamUserRunStates yields stream_open then run_state frames", async () => {
    const frames = [
      `event: stream_open\ndata: ${JSON.stringify({
        user_id: "user-a",
        filter_status: null,
        filter_agent: "",
        keepalive_interval: 25,
      })}\n\n`,
      `event: run_state\ndata: ${JSON.stringify({
        run_id: "r1",
        agent_id: "ag1",
        agent: "researcher",
        user_id: "user-a",
        status: "running",
        ts: "2026-05-22T00:00:00Z",
      })}\n\n`,
      `event: run_state\ndata: ${JSON.stringify({
        run_id: "r1",
        agent_id: "ag1",
        agent: "researcher",
        user_id: "user-a",
        status: "completed",
        stop_reason: "end_turn",
        ts: "2026-05-22T00:00:01Z",
      })}\n\n`,
    ];
    const { client, fetchMock } = makeClient([sseResponse(frames)]);

    const items = [];
    for await (const item of client.streamUserRunStates("user-a")) {
      items.push(item);
    }
    expect(items).toHaveLength(3);
    expect(items[0]?.kind).toBe("open");
    expect(items[1]?.kind).toBe("event");
    if (items[1]?.kind === "event") {
      expect(items[1].payload.run_id).toBe("r1");
      expect(items[1].payload.status).toBe("running");
    }
    if (items[2]?.kind === "event") {
      expect(items[2].payload.status).toBe("completed");
      expect(items[2].payload.stop_reason).toBe("end_turn");
    }
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/user-a/agents/stream",
    );
  });

  it("streamUserRunStates surfaces a sub-run's parent_run_id", async () => {
    const frames = [
      `event: run_state\ndata: ${JSON.stringify({
        run_id: "r_child",
        agent_id: "ag_child",
        agent: "helper",
        user_id: "user-a",
        parent_agent_id: "ag_parent",
        parent_run_id: "r_parent",
        status: "running",
        ts: "2026-09-29T00:00:00Z",
      })}\n\n`,
    ];
    const { client } = makeClient([sseResponse(frames)]);
    const items = [];
    for await (const item of client.streamUserRunStates("user-a")) {
      items.push(item);
    }
    expect(items[0]?.kind).toBe("event");
    if (items[0]?.kind === "event") {
      expect(items[0].payload.parent_run_id).toBe("r_parent");
    }
  });

  it("streamUserRunStates encodes status + agent filters as query params", async () => {
    const { client, fetchMock } = makeClient([sseResponse([])]);
    const iter = client.streamUserRunStates("user-a", {
      statuses: ["completed", "failed"],
      agent: "writer",
    });
    for await (const _ of iter) {
      // drain
    }
    const url = fetchMock.mock.calls[0]![0] as string;
    expect(url).toContain("/v1/users/user-a/agents/stream?");
    expect(url).toContain("status=completed%2Cfailed");
    expect(url).toContain("agent=writer");
  });

  // loomcycle v1.78.0 — the walk filter is SERVER-side, so the only thing the
  // adapter has to get right is putting it on the URL under the name the
  // server's parseStreamFilter reads: `walk_id`. A wrong name is invisible —
  // the server ignores the param, streams everything, and the caller sees a
  // working stream that is quietly unfiltered.
  it("streamUserRunStates sends walkId as the server's ?walk_id= param", async () => {
    const { client, fetchMock } = makeClient([sseResponse([])]);
    for await (const _ of client.streamUserRunStates("user-a", {
      walkId: "run_walk_123",
    })) {
      // drain
    }
    const url = fetchMock.mock.calls[0]![0] as string;
    expect(url).toContain("walk_id=run_walk_123");
    // Not smuggled under some other spelling the server does not read.
    expect(url).not.toContain("walkId=");
  });

  it("streamUserRunStates sends parentRunId as the server's ?parent_run_id= param", async () => {
    const { client, fetchMock } = makeClient([sseResponse([]), sseResponse([])]);
    for await (const _ of client.streamUserRunStates("user-a", { parentRunId: "r_parent_1" })) {
      // drain
    }
    const url = fetchMock.mock.calls[0]![0] as string;
    expect(url).toContain("parent_run_id=r_parent_1");
    expect(url).not.toContain("parentRunId=");
    for await (const _ of client.streamUserRunStates("user-a")) {
      // drain
    }
    expect(fetchMock.mock.calls[1]![0] as string).not.toContain("parent_run_id");
  });

  it("streamUserRunStates omits walk_id when no walk is named", async () => {
    const { client, fetchMock } = makeClient([sseResponse([])]);
    for await (const _ of client.streamUserRunStates("user-a", {
      agent: "writer",
    })) {
      // drain
    }
    const url = fetchMock.mock.calls[0]![0] as string;
    expect(url).not.toContain("walk_id");
  });

  // The open frame's filter_walk_id exists so a caller can tell "the filter
  // matched nothing" from "the server never understood the filter" — both of
  // which look like a stream that stays quiet. It is only useful if the type
  // surfaces it.
  it("streamUserRunStates surfaces the server's echoed walk filter", async () => {
    const frames = [
      `event: stream_open\ndata: ${JSON.stringify({
        user_id: "user-a",
        filter_status: null,
        filter_agent: "",
        filter_walk_id: "run_walk_123",
        keepalive_interval: 25,
      })}\n\n`,
    ];
    const { client } = makeClient([sseResponse(frames)]);
    const items = [];
    for await (const item of client.streamUserRunStates("user-a", {
      walkId: "run_walk_123",
    })) {
      items.push(item);
    }
    expect(items[0]?.kind).toBe("open");
    if (items[0]?.kind === "open") {
      expect(items[0].payload.filter_walk_id).toBe("run_walk_123");
    }
  });

  // The wave correlation is what places an agent WITHIN the walk rather than
  // merely inside it: a fan-out of N shares one wave_id and differs only by
  // wave_index. wave_index 0 is a REAL first position, so it must survive the
  // round trip rather than reading as absent.
  it("streamUserRunStates exposes the wave correlation on parent_context", async () => {
    const frames = [
      `event: run_state\ndata: ${JSON.stringify({
        run_id: "r1",
        agent_id: "ag1",
        agent: "researcher",
        user_id: "user-a",
        status: "running",
        ts: "2026-09-12T00:00:00Z",
        parent_context: {
          walk_id: "run_walk_123",
          wave_id: "wave_1",
          wave_index: 0,
          state: "review",
          state_visit: 3,
        },
      })}\n\n`,
    ];
    const { client } = makeClient([sseResponse(frames)]);
    const items = [];
    for await (const item of client.streamUserRunStates("user-a", {
      walkId: "run_walk_123",
    })) {
      items.push(item);
    }
    expect(items).toHaveLength(1);
    if (items[0]?.kind === "event") {
      const pc = items[0].payload.parent_context;
      expect(pc?.walk_id).toBe("run_walk_123");
      expect(pc?.wave_id).toBe("wave_1");
      expect(pc?.wave_index).toBe(0);
      expect(pc?.state).toBe("review");
      expect(pc?.state_visit).toBe(3);
    }
  });

  it("streamUserRunStates ignores keepalive comment lines", async () => {
    const frames = [
      ": keepalive\n\n",
      `event: run_state\ndata: ${JSON.stringify({
        run_id: "r1",
        agent_id: "ag1",
        agent: "x",
        user_id: "user-a",
        status: "running",
        ts: "2026-05-22T00:00:00Z",
      })}\n\n`,
    ];
    const { client } = makeClient([sseResponse(frames)]);
    const items = [];
    for await (const item of client.streamUserRunStates("user-a")) {
      items.push(item);
    }
    expect(items).toHaveLength(1);
    expect(items[0]?.kind).toBe("event");
  });

  it("streamUserRunStates raises typed error on 401", async () => {
    const { client } = makeClient([errorResponse(401, "bad bearer")]);
    await expect(async () => {
      for await (const _ of client.streamUserRunStates("user-a")) {
        // unreached
      }
    }).rejects.toMatchObject({ name: "AuthError", status: 401 });
  });
});

describe("v0.9.x Channel CRUD — publish / subscribe / peek / ack", () => {
  it("publishChannel scope=global POSTs to /v1/_channels/{name}/publish", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        msg_id: "msg_abc123",
        channel: "team-updates",
        created_at: "2026-05-22T12:00:00.000Z",
      }),
    ]);
    const resp = await client.publishChannel("team-updates", {
      scope: "global",
      payload: { event: "hello" },
    });
    expect(resp.msg_id).toBe("msg_abc123");
    expect(resp.channel).toBe("team-updates");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_channels/team-updates/publish",
    );
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("POST");
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      payload: { event: "hello" },
    });
  });

  it("publishChannel scope=user uses /v1/users/{userId}/channels/{name}/publish", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        msg_id: "msg_def456",
        channel: "inbox",
        created_at: "2026-05-22T12:00:00.000Z",
      }),
    ]);
    await client.publishChannel("inbox", {
      scope: "user",
      userId: "alice",
      payload: { subject: "hi" },
    });
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/alice/channels/inbox/publish",
    );
  });

  it("publishChannel scope=user without userId throws synchronously", async () => {
    const { client } = makeClient([]);
    await expect(
      client.publishChannel("inbox", {
        scope: "user",
        payload: {},
      } as never),
    ).rejects.toThrow(/userId/);
  });

  it("publishChannel maps wire 404 to NotFoundError", async () => {
    const { client } = makeClient([
      errorResponse(404, "channel team-updates not declared in operator yaml"),
    ]);
    await expect(
      client.publishChannel("team-updates", {
        scope: "global",
        payload: {},
      }),
    ).rejects.toMatchObject({ name: "NotFoundError", status: 404 });
  });

  it("subscribeChannel POSTs the long-poll body and returns the batch", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        channel: "team-updates",
        messages: [
          {
            id: "msg_1",
            value: { event: "first" },
            published_at: "2026-05-22T12:00:00.000Z",
          },
        ],
        next_cursor: "cur_xyz",
      }),
    ]);
    const resp = await client.subscribeChannel("team-updates", {
      scope: "global",
      waitMs: 5000,
      maxMessages: 25,
    });
    expect(resp.messages).toHaveLength(1);
    expect(resp.next_cursor).toBe("cur_xyz");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_channels/team-updates/subscribe",
    );
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      wait_ms: 5000,
      max_messages: 25,
    });
  });

  it("peekChannel GETs with query params and never POSTs", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        channel: "team-updates",
        messages: [
          { id: "msg_1", value: { x: 1 }, published_at: "2026-05-22T12:00:00.000Z" },
        ],
        next_cursor: "cur_1",
      }),
    ]);
    const resp = await client.peekChannel("team-updates", {
      scope: "global",
      maxMessages: 5,
      fromCursor: "cur_0",
    });
    expect(resp.messages).toHaveLength(1);
    expect(resp.next_cursor).toBe("cur_1");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_channels/team-updates/peek?from_cursor=cur_0&max_messages=5",
    );
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("ackChannel POSTs the cursor and maps 409 to ConflictError", async () => {
    // First call: happy path.
    const happy = makeClient([jsonResponse({ ok: true })]);
    const r = await happy.client.ackChannel("team-updates", {
      scope: "global",
      cursor: "cur_xyz",
    });
    expect(r.ok).toBe(true);
    expect(happy.fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_channels/team-updates/ack",
    );

    // Second call: cursor regression. The server returns
    // `code: channel_cursor_regression` in the JSON body; the
    // adapter dispatches that to the typed ChannelCursorRegressionError.
    const conflict = makeClient([
      errorResponse(
        409,
        JSON.stringify({
          code: "channel_cursor_regression",
          error: "cursor older than committed",
        }),
      ),
    ]);
    await expect(
      conflict.client.ackChannel("team-updates", {
        scope: "global",
        cursor: "cur_0",
      }),
    ).rejects.toMatchObject({
      name: "ChannelCursorRegressionError",
      status: 409,
    });
  });

  it("channel names with slashes are URL-encoded", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        msg_id: "msg_1",
        channel: "findings/alpha",
        created_at: "2026-05-22T12:00:00.000Z",
      }),
    ]);
    await client.publishChannel("findings/alpha", {
      scope: "global",
      payload: {},
    });
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_channels/findings%2Falpha/publish",
    );
  });
});

describe("v0.9.x n8n polish — debug toggle + parentAgentId filter", () => {
  it("runStreaming yields no _meta events when debug is omitted (default)", async () => {
    const { client } = makeClient([
      sseResponse([
        'event: text\ndata: {"type":"text","text":"hi"}\n\n',
        'event: done\ndata: {"type":"done"}\n\n',
      ]),
    ]);
    const types: string[] = [];
    for await (const ev of client.runStreaming({
      agent: "qa",
      segments: [],
    })) {
      types.push(ev.type);
    }
    expect(types).toEqual(["text", "done"]);
  });

  it("runStreaming with debug:true brackets the real events with synthetic _meta open + close", async () => {
    const { client } = makeClient([
      sseResponse([
        'event: text\ndata: {"type":"text","text":"hi"}\n\n',
        'event: done\ndata: {"type":"done"}\n\n',
      ]),
    ]);
    const events = [];
    for await (const ev of client.runStreaming({
      agent: "qa",
      segments: [],
      debug: true,
    })) {
      events.push(ev);
    }
    expect(events.length).toBe(4);
    expect(events[0]!.type).toBe("_meta");
    expect(events[0]!.meta_subtype).toBe("stream_open");
    expect(events[1]!.type).toBe("text");
    expect(events[2]!.type).toBe("done");
    expect(events[3]!.type).toBe("_meta");
    expect(events[3]!.meta_subtype).toBe("stream_close");
    expect(events[3]!.meta_reason).toBe("eof");
  });

  it("continueSession debug:true wraps the inner stream too", async () => {
    const { client } = makeClient([
      sseResponse(['event: done\ndata: {"type":"done"}\n\n']),
    ]);
    const events = [];
    for await (const ev of client.continueSession({
      sessionId: "s1",
      segments: [],
      debug: true,
    })) {
      events.push(ev);
    }
    expect(events.map((e) => e.type)).toEqual([
      "_meta",
      "done",
      "_meta",
    ]);
    expect(events[0]!.meta_subtype).toBe("stream_open");
    expect(events[2]!.meta_subtype).toBe("stream_close");
  });

  it("streamUserRunStates with debug:true yields a kind=close item on EOF", async () => {
    const { client } = makeClient([
      sseResponse([
        `event: run_state\ndata: ${JSON.stringify({
          run_id: "r1",
          agent_id: "ag1",
          agent: "x",
          user_id: "u",
          status: "running",
          ts: "2026-05-22T00:00:00Z",
        })}\n\n`,
      ]),
    ]);
    const kinds = [];
    for await (const item of client.streamUserRunStates("u", { debug: true })) {
      kinds.push(item.kind);
    }
    expect(kinds).toEqual(["event", "close"]);
  });

  it("streamUserRunStates without debug yields no close item", async () => {
    const { client } = makeClient([
      sseResponse([
        `event: run_state\ndata: ${JSON.stringify({
          run_id: "r1",
          agent_id: "ag1",
          agent: "x",
          user_id: "u",
          status: "running",
          ts: "2026-05-22T00:00:00Z",
        })}\n\n`,
      ]),
    ]);
    const kinds = [];
    for await (const item of client.streamUserRunStates("u")) {
      kinds.push(item.kind);
    }
    expect(kinds).toEqual(["event"]);
  });

  it("streamUserRunStates parentAgentId filters out events whose parent_agent_id differs", async () => {
    const { client } = makeClient([
      sseResponse([
        `event: stream_open\ndata: ${JSON.stringify({
          user_id: "u",
          filter_status: null,
          filter_agent: "",
          keepalive_interval: 25,
        })}\n\n`,
        // Two events with different parent_agent_ids.
        `event: run_state\ndata: ${JSON.stringify({
          run_id: "r1",
          agent_id: "ag1",
          agent: "x",
          user_id: "u",
          parent_agent_id: "parent_target",
          status: "completed",
          ts: "2026-05-22T00:00:00Z",
        })}\n\n`,
        `event: run_state\ndata: ${JSON.stringify({
          run_id: "r2",
          agent_id: "ag2",
          agent: "x",
          user_id: "u",
          parent_agent_id: "parent_other",
          status: "completed",
          ts: "2026-05-22T00:00:01Z",
        })}\n\n`,
      ]),
    ]);
    const items = [];
    for await (const item of client.streamUserRunStates("u", {
      parentAgentId: "parent_target",
    })) {
      items.push(item);
    }
    // open frame always yielded, then only the event with the matching
    // parent — the second event is filtered out client-side.
    expect(items.length).toBe(2);
    expect(items[0]!.kind).toBe("open");
    expect(items[1]!.kind).toBe("event");
    expect(items[1]!.kind === "event" && items[1]!.payload.run_id).toBe("r1");
  });

  it("listUserAgents parentAgentId narrows the result client-side", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        agents: [
          { agent_id: "a1", run_id: "r1", session_id: "s1", agent: "x", parent_agent_id: "parent_target", status: "running", started_at: "2026-05-22T00:00:00Z" },
          { agent_id: "a2", run_id: "r2", session_id: "s2", agent: "x", parent_agent_id: "parent_other", status: "running", started_at: "2026-05-22T00:00:01Z" },
          { agent_id: "a3", run_id: "r3", session_id: "s3", agent: "x", parent_agent_id: "parent_target", status: "running", started_at: "2026-05-22T00:00:02Z" },
        ],
      }),
    ]);
    const out = await client.listUserAgents("u", {
      parentAgentId: "parent_target",
    });
    expect(out.length).toBe(2);
    expect(out.map((a) => a.agent_id).sort()).toEqual(["a1", "a3"]);
    // Server-side: no query param for parent (filter is client-side).
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/users/u/agents",
    );
  });

  it("listUserAgents returns all agents when parentAgentId is omitted or empty string", async () => {
    const seed = [
      { agent_id: "a1", run_id: "r1", session_id: "s1", agent: "x", parent_agent_id: "p", status: "running", started_at: "2026-05-22T00:00:00Z" },
      { agent_id: "a2", run_id: "r2", session_id: "s2", agent: "x", parent_agent_id: null, status: "running", started_at: "2026-05-22T00:00:01Z" },
    ];
    const omitted = makeClient([jsonResponse({ agents: seed })]);
    expect((await omitted.client.listUserAgents("u")).length).toBe(2);

    const empty = makeClient([jsonResponse({ agents: seed })]);
    expect(
      (await empty.client.listUserAgents("u", { parentAgentId: "" })).length,
    ).toBe(2);
  });

  // Defensive: when the dataset contains a row with parent_agent_id === null
  // AND the filter is a non-null string, the null row MUST be excluded.
  // JS `null === "parent_target"` is false at runtime, but a future
  // refactor that uses == or a different comparator could regress this.
  it("listUserAgents excludes parent_agent_id=null rows when filter is set to a non-null string", async () => {
    const { client } = makeClient([
      jsonResponse({
        agents: [
          { agent_id: "match",  run_id: "r1", session_id: "s1", agent: "x", parent_agent_id: "parent_target", status: "running", started_at: "2026-05-22T00:00:00Z" },
          { agent_id: "null_p", run_id: "r2", session_id: "s2", agent: "x", parent_agent_id: null,             status: "running", started_at: "2026-05-22T00:00:01Z" },
          { agent_id: "other",  run_id: "r3", session_id: "s3", agent: "x", parent_agent_id: "parent_other",  status: "running", started_at: "2026-05-22T00:00:02Z" },
        ],
      }),
    ]);
    const out = await client.listUserAgents("u", {
      parentAgentId: "parent_target",
    });
    // Only the "match" row should survive. The null-parent row must
    // NOT silently match the "parent_target" filter.
    expect(out.map((a) => a.agent_id)).toEqual(["match"]);
  });

  // Stream-side error with debug:true: the close frame fires (with
  // meta_reason set to the error class name) before the error
  // propagates to the consumer's try/catch. Simulates the abort path
  // by building an SSE response whose stream errors on first read.
  it("runStreaming debug:true yields a stream_close frame before re-throwing on stream-side error", async () => {
    const failingStream = new ReadableStream({
      start(controller) {
        const err = new DOMException("aborted by signal", "AbortError");
        controller.error(err);
      },
    });
    const failingResponse = () =>
      new Response(failingStream, {
        status: 200,
        headers: { "Content-Type": "text/event-stream" },
      });

    const { client } = makeClient([failingResponse]);
    const events: Array<{ type: string; meta_subtype?: string; meta_reason?: string }> = [];
    let caught: unknown;
    try {
      for await (const ev of client.runStreaming({
        agent: "qa",
        segments: [],
        debug: true,
      })) {
        events.push({
          type: ev.type,
          meta_subtype: ev.meta_subtype,
          meta_reason: ev.meta_reason,
        });
      }
    } catch (e) {
      caught = e;
    }
    // Two synthetic frames before the throw — open then close
    // (with meta_reason captured from the inner error's `.name`).
    expect(events.length).toBe(2);
    expect(events[0]!.meta_subtype).toBe("stream_open");
    expect(events[1]!.meta_subtype).toBe("stream_close");
    expect(events[1]!.meta_reason).toBe("AbortError");
    // The original error still surfaces to the consumer.
    expect((caught as Error | undefined)?.name).toBe("AbortError");
  });

  // streamUserRunStates analogue: a close item with reason set to the
  // error class name fires before the stream-side throw propagates.
  it("streamUserRunStates debug:true yields a kind=close item with error reason before re-throwing", async () => {
    const failingStream = new ReadableStream({
      start(controller) {
        const err = new DOMException("aborted by signal", "AbortError");
        controller.error(err);
      },
    });
    const failingResponse = () =>
      new Response(failingStream, {
        status: 200,
        headers: { "Content-Type": "text/event-stream" },
      });

    const { client } = makeClient([failingResponse]);
    const items: Array<{ kind: string; reason?: string }> = [];
    let caught: unknown;
    try {
      for await (const item of client.streamUserRunStates("u", { debug: true })) {
        items.push({
          kind: item.kind,
          reason: item.kind === "close" ? item.payload.reason : undefined,
        });
      }
    } catch (e) {
      caught = e;
    }
    expect(items.length).toBe(1);
    expect(items[0]!.kind).toBe("close");
    expect(items[0]!.reason).toBe("AbortError");
    expect((caught as Error | undefined)?.name).toBe("AbortError");
  });
});
