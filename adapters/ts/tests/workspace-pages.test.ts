/**
 * Tests for the workspace page client surface (RFC HI):
 *   - getExposure()          → GET    /v1/workspaces/exposures/{id}
 *   - listExposures()        → GET    /v1/workspaces/exposures
 *   - leaseExposure()        → POST   /v1/workspaces/exposure-leases/{id} {ttl_s}
 *   - releaseExposureLease() → DELETE /v1/workspaces/exposure-leases/{id}
 *   - exposureFrame()        → POST   /v1/workspaces/exposure-frames/{id}
 *
 * The lease lives at exposure-leases/{id}, not exposures/{id}/lease: the page
 * itself is served under exposures/{id}/…, and a POST there would reach the
 * page's application, not the lease.
 */

import { describe, it, expect } from "vitest";
import { makeClient, jsonResponse, noContentResponse } from "./helpers.js";
import { LoomcycleError } from "../src/errors.js";

const BASE = "http://test-loomcycle:8787";

describe("getExposure", () => {
  it("GETs the page's state by id and returns it as sent", async () => {
    const state = {
      exposure_id: "4f1c",
      state: "closed",
      title: "Sales",
      kind: "page",
      workspace: "site",
      run_id: "r1",
      closed_reason: "idle",
      closed_at: "2026-11-28T10:00:00Z",
    };
    const { client, fetchMock } = makeClient([jsonResponse(state)]);

    const got = await client.getExposure("4f1c");

    expect(got).toEqual(state);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposures/4f1c`);
    expect(init!.method).toBe("GET");
    expect((init!.headers as Record<string, string>).Authorization).toBe("Bearer test-bearer");
  });

  it("encodes the id so it cannot reach the page's own path", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ code: "not_found", error: "no such page" }, 404),
    ]);

    const err = await client.getExposure("a/b").catch((e: unknown) => e);

    expect(fetchMock.mock.calls[0]![0]).toBe(`${BASE}/v1/workspaces/exposures/a%2Fb`);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(404);
  });
});

describe("listExposures", () => {
  it("GETs the caller's live pages and unwraps the list", async () => {
    const page = {
      exposure_id: "4f1c",
      state: "live",
      title: "Sales",
      kind: "panel",
      workspace: "site",
      run_id: "r1",
      expires_at: "2026-11-28T10:15:00Z",
      lease_expires_at: "2026-11-28T18:00:00Z",
    };
    const { client, fetchMock } = makeClient([jsonResponse({ exposures: [page] })]);

    const got = await client.listExposures();

    expect(got).toEqual([page]);
    expect(fetchMock.mock.calls[0]![0]).toBe(`${BASE}/v1/workspaces/exposures`);
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("returns an empty list when the caller has no live page", async () => {
    const { client } = makeClient([jsonResponse({ exposures: [] })]);

    expect(await client.listExposures()).toEqual([]);
  });
});

describe("leaseExposure", () => {
  it("POSTs ttl_s to the lease route, not under the page's own path", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ lease_expires_at: "2026-11-28T18:00:00Z" }),
    ]);

    const got = await client.leaseExposure("4f1c", 3600);

    expect(got.lease_expires_at).toBe("2026-11-28T18:00:00Z");
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposure-leases/4f1c`);
    expect(init!.method).toBe("POST");
    expect(JSON.parse(init!.body as string)).toEqual({ ttl_s: 3600 });
    expect((init!.headers as Record<string, string>).Authorization).toBe("Bearer test-bearer");
  });

  it("raises leases_off when the operator turned leases off", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "leases_off", error: "leases are off" }, 403),
    ]);

    const err = await client.leaseExposure("4f1c", 60).catch((e: unknown) => e);

    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(403);
    expect((err as LoomcycleError).code).toBe("leases_off");
  });

  it("raises the 400 naming the bound for a ttl over max_lease_s", async () => {
    const { client } = makeClient([
      jsonResponse(
        { code: "invalid_argument", error: "ttl_s must be 1 to workspace.expose.max_lease_s (28800)" },
        400,
      ),
    ]);

    const err = await client.leaseExposure("4f1c", 99999).catch((e: unknown) => e);

    expect((err as LoomcycleError).status).toBe(400);
    expect((err as LoomcycleError).code).toBe("invalid_argument");
  });
});

describe("releaseExposureLease", () => {
  it("DELETEs the lease route and resolves on 204", async () => {
    const { client, fetchMock } = makeClient([noContentResponse()]);

    await expect(client.releaseExposureLease("4f1c")).resolves.toBeUndefined();

    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposure-leases/4f1c`);
    expect(init!.method).toBe("DELETE");
  });
});

describe("exposureFrame", () => {
  it("POSTs the frame mint with no body and returns the frame path", async () => {
    const frame = {
      frame_path: "/v1/workspaces/exposures/4f1c/~f/lxf1.abc/",
      expires_at: "2026-11-28T10:10:00Z",
    };
    const { client, fetchMock } = makeClient([jsonResponse(frame)]);

    const got = await client.exposureFrame("4f1c");

    expect(got).toEqual(frame);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposure-frames/4f1c`);
    expect(init!.method).toBe("POST");
    expect(init!.body).toBeUndefined();
    expect((init!.headers as Record<string, string>).Authorization).toBe("Bearer test-bearer");
  });

  it("raises frame_unavailable when the server has no secret key", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "frame_unavailable", error: "this server issues no page frames" }, 503),
    ]);

    const err = await client.exposureFrame("4f1c").catch((e: unknown) => e);

    expect((err as LoomcycleError).status).toBe(503);
    expect((err as LoomcycleError).code).toBe("frame_unavailable");
  });
});
