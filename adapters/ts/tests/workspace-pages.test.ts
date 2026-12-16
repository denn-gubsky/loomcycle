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

// ── RFC IH: shared and persistent surfaces ────────────────────────────────

describe("listExposures (RFC IH)", () => {
  it("lists the surfaces shared with the caller, with role, owner and agent", async () => {
    const row = {
      exposure_id: "9a0b",
      state: "live",
      title: "Board",
      kind: "page",
      workspace: "",
      run_id: "",
      role: "viewer",
      owner: "alice",
      agent: "planner",
    };
    const { client, fetchMock } = makeClient([jsonResponse({ exposures: [row] })]);

    const got = await client.listExposures({ shared: true });

    expect(got).toEqual([row]);
    expect(fetchMock.mock.calls[0]![0]).toBe(`${BASE}/v1/workspaces/exposures?shared=true`);
  });

  it("lists the caller's persistent surfaces with their owner state", async () => {
    const row = {
      exposure_id: "9a0b",
      state: "live",
      title: "Board",
      kind: "page",
      workspace: "plan",
      run_id: "r1",
      owner_state: "parked",
      on_event: "queue",
      parked_since: "2026-12-16T10:00:00Z",
      queued_events: 2,
    };
    const { client, fetchMock } = makeClient([jsonResponse({ exposures: [row] })]);

    const got = await client.listExposures({ persistent: true });

    expect(got).toEqual([row]);
    expect(fetchMock.mock.calls[0]![0]).toBe(`${BASE}/v1/workspaces/exposures?persistent=true`);
  });

  it("refuses shared and persistent together without a request", async () => {
    const { client, fetchMock } = makeClient([]);

    await expect(client.listExposures({ shared: true, persistent: true })).rejects.toBeInstanceOf(TypeError);
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe("exposureMembers", () => {
  it("GETs a surface's entries at exposure-members/{id}", async () => {
    const body = {
      exposure_id: "9a0b",
      members: [
        { kind: "user", id: "bob", role: "participant" },
        { kind: "group", id: "proj", role: "viewer", expires_at: "2026-12-20T00:00:00Z" },
      ],
    };
    const { client, fetchMock } = makeClient([jsonResponse(body)]);

    expect(await client.exposureMembers("9a0b")).toEqual(body);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposure-members/9a0b`);
    expect(init!.method).toBe("GET");
  });
});

describe("setExposureMembers", () => {
  it("PUTs {members, mode, with_feeds} and returns each entry's outcome", async () => {
    const answer = {
      exposure_id: "9a0b",
      members: [
        { kind: "user", id: "bob", role: "participant", status: "added" },
        { kind: "user", id: "zed", role: "viewer", status: "refused", error: "member_not_found" },
      ],
    };
    const { client, fetchMock } = makeClient([jsonResponse(answer)]);

    const got = await client.setExposureMembers(
      "9a0b",
      [
        { kind: "user", id: "bob", role: "participant" },
        { kind: "user", id: "zed", role: "viewer" },
      ],
      { mode: "replace", withFeeds: true },
    );

    expect(got).toEqual(answer);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposure-members/9a0b`);
    expect(init!.method).toBe("PUT");
    expect(JSON.parse(init!.body as string)).toEqual({
      members: [
        { kind: "user", id: "bob", role: "participant" },
        { kind: "user", id: "zed", role: "viewer" },
      ],
      mode: "replace",
      with_feeds: true,
    });
  });

  it("sends only members when no mode or feeds are asked (the server's add)", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ exposure_id: "9a0b", members: [] })]);

    await client.setExposureMembers("9a0b", [{ kind: "group", id: "proj", role: "viewer" }]);

    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      members: [{ kind: "group", id: "proj", role: "viewer" }],
    });
  });

  it("surfaces sharing_off as a 403", async () => {
    const { client } = makeClient([jsonResponse({ code: "sharing_off", error: "sharing is off" }, 403)]);

    const err = await client.setExposureMembers("9a0b", [{ kind: "user", id: "bob", role: "viewer" }]).catch((e: unknown) => e);

    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(403);
  });
});

describe("removeExposureMembers / leaveExposure", () => {
  it("DELETEs the named entries in the body", async () => {
    const answer = { exposure_id: "9a0b", removed: [{ kind: "user", id: "bob", role: "participant" }] };
    const { client, fetchMock } = makeClient([jsonResponse(answer)]);

    expect(await client.removeExposureMembers("9a0b", [{ kind: "user", id: "bob" }])).toEqual(answer);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposure-members/9a0b`);
    expect(init!.method).toBe("DELETE");
    expect((init!.headers as Record<string, string>)["Content-Type"]).toBe("application/json");
    expect(JSON.parse(init!.body as string)).toEqual({ members: [{ kind: "user", id: "bob" }] });
  });

  it('sends {all: true} for "all"', async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ exposure_id: "9a0b", removed: [] })]);

    await client.removeExposureMembers("9a0b", "all");

    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({ all: true });
  });

  it("refuses an empty list without a request (it would read as leaving)", async () => {
    const { client, fetchMock } = makeClient([]);

    await expect(client.removeExposureMembers("9a0b", [])).rejects.toBeInstanceOf(TypeError);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("leaves with an empty DELETE body", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ exposure_id: "9a0b", left: true })]);

    expect(await client.leaveExposure("9a0b")).toEqual({ exposure_id: "9a0b", left: true });
    const init = fetchMock.mock.calls[0]![1]!;
    expect(init.method).toBe("DELETE");
    expect(init.body).toBeUndefined();
  });
});

describe("closeExposure / updateExposurePersist", () => {
  it("DELETEs the page itself (no trailing slash) to close it", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ exposure_id: "9a0b", closed: true })]);

    expect(await client.closeExposure("9a0b")).toEqual({ exposure_id: "9a0b", closed: true });
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposures/9a0b`);
    expect(init!.method).toBe("DELETE");
  });

  it("PATCHes on_event", async () => {
    const answer = { exposure_id: "9a0b", persist: true, state: "live", on_event: "start" };
    const { client, fetchMock } = makeClient([jsonResponse(answer)]);

    expect(await client.updateExposurePersist("9a0b", { on_event: "start" })).toEqual(answer);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${BASE}/v1/workspaces/exposures/9a0b`);
    expect(init!.method).toBe("PATCH");
    expect(JSON.parse(init!.body as string)).toEqual({ on_event: "start" });
  });

  it("PATCHes persist false and reads the closed answer", async () => {
    const answer = { exposure_id: "9a0b", persist: false, state: "closed", closed_reason: "released" };
    const { client, fetchMock } = makeClient([jsonResponse(answer)]);

    expect(await client.updateExposurePersist("9a0b", { persist: false })).toEqual(answer);
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({ persist: false });
  });
});
