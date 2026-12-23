// adapters/ts/tests/model-config.test.ts — the model configuration changed at
// run time (RFC IU).

import { describe, expect, it } from "vitest";

import { jsonResponse, makeClient } from "./helpers.js";
import { InvalidArgumentError, LoomcycleError, SessionBusyError, UnavailableError } from "../src/index.js";
import type { ModelConfigPatch } from "../src/index.js";

const base = "http://test-loomcycle:8787/v1/_model_config";
const result = { scope: "tenant", tenant: "acme", revision: 3, can_edit: true };

describe("model configuration", () => {
  it("sends each call to its route", async () => {
    const { client, fetchMock } = makeClient(Array.from({ length: 10 }, () => jsonResponse({ ...result, test: { ok: true }, models: ["m"] })));
    const patch: ModelConfigPatch = { tiers: { middle: ["fast"], low: null }, defaults: null };
    await client.getModelConfig();
    await client.getModelConfig({ scope: "deployment" });
    await client.updateModelConfig(patch, { baseRevision: 0, tenant: "a b" });
    await client.updateModelConfig(patch, { dryRun: true });
    await client.deleteModelConfig({ baseRevision: 0, dryRun: true });
    await client.listModelConfigRevisions({ revision: 2 });
    await client.restoreModelConfig(2, { baseRevision: 3 });
    expect((await client.testModel({ model: "fast" })).ok).toBe(true);
    expect(await client.listModelConfigProviderModels("my/own", { tenant: "acme" })).toEqual(["m"]);
    await client.setModelConfigPolicy(null, { tenant: "acme" });

    const calls = fetchMock.mock.calls.map((c) => {
      const init = c[1] as RequestInit;
      return [init.method, c[0], init.body === undefined ? undefined : JSON.parse(init.body as string)];
    });
    expect(calls).toEqual([
      ["GET", base, undefined],
      ["GET", `${base}?scope=deployment`, undefined],
      // null reaches the server: it takes an entry out of the layer.
      ["PATCH", `${base}?tenant=a+b`, { base_revision: 0, patch: { tiers: { middle: ["fast"], low: null }, defaults: null } }],
      ["PATCH", base, { dry_run: true, patch: { tiers: { middle: ["fast"], low: null }, defaults: null } }],
      ["DELETE", `${base}?base_revision=0&dry_run=true`, undefined],
      ["GET", `${base}/revisions?revision=2`, undefined],
      ["POST", `${base}:restore`, { revision: 2, base_revision: 3 }],
      ["POST", `${base}:test`, { model: "fast" }],
      ["GET", `${base}/providers/my%2Fown/models?tenant=acme`, undefined],
      ["PUT", `${base}/policy?tenant=acme`, { policy: null }],
    ]);
  });

  it("names every entry of a refused change", async () => {
    const problems = [
      { path: "tiers.middle", message: "x".repeat(1500) },
      { path: "models.robot", message: "runs code" },
    ];
    const { client } = makeClient([
      () => new Response(JSON.stringify({ code: "invalid_model_config", error: "refused", problems }), { status: 400 }),
    ]);
    const err = await client.updateModelConfig({}, { dryRun: true }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(InvalidArgumentError);
    expect((err as InvalidArgumentError).problems).toEqual(problems);
  });

  it("keeps a revision conflict apart from a busy session", async () => {
    const { client } = makeClient([
      () => new Response(JSON.stringify({ code: "revision_conflict", error: "saved by session-ops" }), { status: 409 }),
    ]);
    const err = await client.updateModelConfig({}, { baseRevision: 1 }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect(err).not.toBeInstanceOf(SessionBusyError);
    expect((err as LoomcycleError).code).toBe("revision_conflict");
  });

  it("says a run refused for an unreadable configuration can be sent again", async () => {
    const { client } = makeClient([
      () => new Response(JSON.stringify({ code: "model_config_unavailable", error: "try later" }), { status: 503 }),
    ]);
    const err = await client.getModelConfig().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(UnavailableError);
    expect((err as UnavailableError).retryable).toBe(true);
  });
});
