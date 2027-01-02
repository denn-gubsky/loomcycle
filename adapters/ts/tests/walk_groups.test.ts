import { describe, expect, it } from "vitest";
import { BackpressureError } from "../src/index.js";
import { jsonResponse, makeClient, noContentResponse } from "./helpers.js";

const BASE = "http://test-loomcycle:8787/v1/_walk_groups";

describe("walk groups", () => {
  it("lists them, with the admin-only tenant focus", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ groups: [{ tenant: "acme", name: "dev", max_running: 3, running: 2, queued: 1 }] }),
      jsonResponse({ groups: [] }),
    ]);
    const res = await client.listWalkGroups();
    expect(res.groups[0]).toMatchObject({ name: "dev", running: 2, queued: 1 });
    expect(fetchMock.mock.calls[0]![0]).toBe(BASE);
    await client.listWalkGroups({ tenant: "globex" });
    expect(fetchMock.mock.calls[1]![0]).toBe(`${BASE}?tenant=globex`);
  });

  it("PUTs the name and the number", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ tenant: "acme", name: "dev", max_running: 5, running: 0, queued: 0 })]);
    expect((await client.setWalkGroup({ name: "dev", max_running: 5 })).max_running).toBe(5);
    const [url, init] = fetchMock.mock.calls[0]!;
    expect([url, init.method]).toEqual([BASE, "PUT"]);
    expect(JSON.parse(init.body as string)).toEqual({ name: "dev", max_running: 5 });
  });

  it("DELETEs by name, escaped", async () => {
    const { client, fetchMock } = makeClient([noContentResponse()]);
    await client.deleteWalkGroup("team/dev", { tenant: "globex" });
    const [url, init] = fetchMock.mock.calls[0]!;
    expect([url, init.method]).toEqual([`${BASE}?name=team%2Fdev&tenant=globex`, "DELETE"]);
  });
});

describe("a team in a walk group", () => {
  it("sends admission, and hands back a waiting walk's place", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ name: "dev", def_id: "d1", run_id: "r_1", status: "queued", queue_position: 2 }),
    ]);
    const res = await client.runTeam({ name: "dev", mode: "detach", admission: "wait" });
    expect([res.status, res.queue_position]).toEqual(["queued", 2]);
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toMatchObject({ op: "run", admission: "wait" });
  });

  it.each(["walk_limit", "walk_queue_full"])("429 %s is backpressure with its code", async (code) => {
    const { client } = makeClient([jsonResponse({ code, error: "full", group: "dev", tool: "TeamDef" }, 429)]);
    const err = await client.runTeam({ name: "dev", admission: "reject" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(BackpressureError);
    expect((err as BackpressureError).code).toBe(code);
  });
});
