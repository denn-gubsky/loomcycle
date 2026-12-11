// adapters/ts/tests/design-systems.test.ts — RFC HM Amendment 4 designSystemDef.

import { describe, expect, it } from "vitest";

import { jsonResponse, makeClient } from "./helpers.js";
import { SubstrateToolRefusedError, type DesignSystemDefRecord } from "../src/index.js";

describe("designSystemDef", () => {
  it("posts the design to /v1/_designsystemdef and returns the envelope", async () => {
    const record: DesignSystemDefRecord = {
      def_id: "dsd_0123456789abcdef",
      name: "brand",
      version: 1,
      content_sha256: "ab",
      created_at: "2026-12-09T00:00:00Z",
      retired: false,
      promoted: true,
    };
    const { client, fetchMock } = makeClient([jsonResponse(record)]);

    const design = { label: "Brand", density: "compact" };
    const result = (await client.designSystemDef({ op: "create", name: "brand", design })) as DesignSystemDefRecord;

    expect(result.promoted).toBe(true);
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_designsystemdef");
    expect((call[1] as RequestInit).method).toBe("POST");
    expect(JSON.parse((call[1] as RequestInit).body as string)).toEqual({ op: "create", name: "brand", design });
  });

  it("surfaces a tool refusal as SubstrateToolRefusedError", async () => {
    const refusalBody = JSON.stringify({
      code: "tool_refused",
      tool: "DesignSystemDef",
      error: 'create: low_contrast: theme "light": fg on bg is 1.30:1, under the floor of 4.5:1',
    });
    const { client } = makeClient([
      () => new Response(refusalBody, { status: 422, headers: { "Content-Type": "application/json" } }),
    ]);
    await expect(client.designSystemDef({ op: "create", name: "brand", design: {} })).rejects.toBeInstanceOf(
      SubstrateToolRefusedError,
    );
  });
});
