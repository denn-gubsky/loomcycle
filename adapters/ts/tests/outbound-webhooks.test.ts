// adapters/ts/tests/outbound-webhooks.test.ts — RFC HX outboundWebhookDef.

import { describe, expect, it } from "vitest";

import { jsonResponse, makeClient } from "./helpers.js";
import {
  SubstrateToolRefusedError,
  type OutboundWebhookDefinition,
  type OutboundWebhookDefRow,
  type OutboundWebhookDeliveriesResponse,
  type OutboundWebhookTestResult,
} from "../src/index.js";

const definition: OutboundWebhookDefinition = {
  description: "Open a ticket",
  url: "https://tickets.example/v1/queues/{queue}/tickets",
  auth: { kind: "bearer", credential: "$cred:tickets" },
  params: { queue: { in: "path", enum: ["support", "billing"] } },
  modes: ["call", "send"],
  send: { max_attempts: 5 },
};

function row(over: Partial<OutboundWebhookDefRow> = {}): OutboundWebhookDefRow {
  return {
    def_id: "owd_1",
    name: "tickets",
    level: "tenant",
    user_id: "",
    version: 1,
    parent_def_id: "",
    description: "",
    content_sha256: "ab",
    created_at: "2026-12-10T00:00:00Z",
    created_by: "op",
    retired: false,
    definition,
    promoted: true,
    ...over,
  };
}

function bodyOf(call: unknown[]): unknown {
  return JSON.parse((call[1] as RequestInit).body as string);
}

describe("outboundWebhookDef", () => {
  it("posts the op to /v1/_outboundwebhookdef as given", async () => {
    const result: OutboundWebhookTestResult = {
      def_id: "owd_1",
      name: "tickets",
      version: 1,
      delivery_id: "whd_1",
      status: 201,
      ok: true,
      body: "{}",
      duration_ms: 12,
    };
    const { client, fetchMock } = makeClient([jsonResponse(result)]);

    const out = (await client.outboundWebhookDef({
      op: "test",
      name: "tickets",
      params: { queue: "support" },
      body: { title: "printer" },
    })) as OutboundWebhookTestResult;

    expect(out.ok).toBe(true);
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_outboundwebhookdef");
    expect((call[1] as RequestInit).method).toBe("POST");
    expect(bodyOf(call)).toEqual({
      op: "test",
      name: "tickets",
      params: { queue: "support" },
      body: { title: "printer" },
    });
  });

  it("createOutboundWebhookDef sends the whole definition with the level", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(row({ level: "user", user_id: "alice" }))]);

    const out = await client.createOutboundWebhookDef("tickets", definition, {
      level: "user",
      userId: "alice",
      description: "first",
      promote: false,
    });

    expect(out.user_id).toBe("alice");
    expect(bodyOf(fetchMock.mock.calls[0]!)).toEqual({
      op: "create",
      name: "tickets",
      definition,
      level: "user",
      user_id: "alice",
      description: "first",
      promote: false,
    });
  });

  it("forkOutboundWebhookDef without a definition keeps the parent's", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(row({ version: 2, parent_def_id: "owd_1" }))]);

    const out = await client.forkOutboundWebhookDef("tickets", undefined, { parentDefId: "owd_1" });

    expect(out.version).toBe(2);
    expect(bodyOf(fetchMock.mock.calls[0]!)).toEqual({ op: "fork", name: "tickets", parent_def_id: "owd_1" });
  });

  it("deliveries reads back each delivery's state", async () => {
    const page: OutboundWebhookDeliveriesResponse = {
      name: "tickets",
      level: "tenant",
      user_id: "",
      deliveries: [
        {
          delivery_id: "whd_2",
          name: "tickets",
          state: "dead",
          attempts: 5,
          queued_at: "2026-12-10T00:00:00Z",
          last_status: 503,
          finished_at: "2026-12-10T01:00:00Z",
          mode: "send",
          def_id: "owd_1",
          run_id: "run_1",
        },
      ],
      next_before: "1.whd_2",
    };
    const { client, fetchMock } = makeClient([jsonResponse(page)]);

    const out = (await client.outboundWebhookDef({
      op: "deliveries",
      name: "tickets",
      state: "dead",
      limit: 1,
    })) as OutboundWebhookDeliveriesResponse;

    expect(out.deliveries[0]!.state).toBe("dead");
    expect(bodyOf(fetchMock.mock.calls[0]!)).toEqual({ op: "deliveries", name: "tickets", state: "dead", limit: 1 });
  });

  it("surfaces a tool refusal as SubstrateToolRefusedError", async () => {
    const refusalBody = JSON.stringify({
      code: "tool_refused",
      tool: "OutboundWebhookDef",
      error: "create: definition: unknown field \"credentail\"",
    });
    const { client } = makeClient([
      () => new Response(refusalBody, { status: 422, headers: { "Content-Type": "application/json" } }),
    ]);
    await expect(client.createOutboundWebhookDef("tickets", definition)).rejects.toBeInstanceOf(
      SubstrateToolRefusedError,
    );
  });
});

// A misspelt key in a bare literal must not compile: the definition is
// closed, as the server decodes it strictly.
export function _closedDefinition(): OutboundWebhookDefinition {
  // @ts-expect-error -- "credentail" is not a key of OutboundWebhookAuth
  return { url: "https://x.example/", auth: { credentail: "$cred:x" } };
}
