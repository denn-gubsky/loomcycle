// adapters/ts/tests/fonts.test.ts — RFC HM Amendment 5 fontDef.

import { describe, expect, it } from "vitest";

import { jsonResponse, makeClient } from "./helpers.js";
import { SubstrateToolRefusedError, type FontDefRecord } from "../src/index.js";

describe("fontDef", () => {
  it("posts the font with its base64 faces to /v1/_fontdef and returns the envelope", async () => {
    const record: FontDefRecord = {
      def_id: "fnt_0123456789abcdef",
      name: "acme-sans",
      version: 1,
      content_sha256: "ab",
      created_at: "2026-12-15T00:00:00Z",
      created_by: "op-acme",
      retired: false,
      definition: {
        family: "Acme Sans",
        license: "OFL-1.1",
        faces: [{ weight: 400, style: "normal", sha256: "c".repeat(64), size: 4 }],
      },
      promoted: true,
    };
    const { client, fetchMock } = makeClient([jsonResponse(record)]);

    const input = {
      op: "create" as const,
      name: "acme-sans",
      family: "Acme Sans",
      license: "OFL-1.1",
      faces: [{ weight: 400, style: "normal" as const, data: "d09GMg==" }],
    };
    const result = (await client.fontDef(input)) as FontDefRecord;

    expect(result.definition.faces[0]!.sha256).toBe("c".repeat(64));
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_fontdef");
    expect((call[1] as RequestInit).method).toBe("POST");
    expect(JSON.parse((call[1] as RequestInit).body as string)).toEqual(input);
  });

  it("surfaces a tool refusal as SubstrateToolRefusedError", async () => {
    const refusalBody = JSON.stringify({
      code: "tool_refused",
      tool: "FontDef",
      error: "create: face 1: the face is not WOFF2 (no wOF2 signature); only WOFF2 is taken",
    });
    const { client } = makeClient([
      () => new Response(refusalBody, { status: 422, headers: { "Content-Type": "application/json" } }),
    ]);
    await expect(
      client.fontDef({ op: "create", name: "acme-sans", family: "Acme Sans", license: "OFL-1.1", faces: [] }),
    ).rejects.toBeInstanceOf(SubstrateToolRefusedError);
  });
});
