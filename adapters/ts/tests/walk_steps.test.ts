import { describe, expect, it } from "vitest";
import { NotFoundError } from "../src/index.js";
import { jsonResponse, makeClient } from "./helpers.js";

const BASE = "http://test-loomcycle:8787/v1/walks/r_w/steps";

describe("listWalkSteps", () => {
  it("GETs the walk's steps with the page arguments and returns the page as sent", async () => {
    const page = {
      walk_id: "r_w", status: "completed", terminal: "done", recorded: "partial", next_cursor: "step_9", by_withheld: true,
      steps: [
        { state: "review", visit: 2, handler: "agent", outcome: "done", edge: "success", next: "done", started_at: "t0", ended_at: "t1",
          members: [{ run_id: "r_m", agent: "reviewer", status: "completed", answer: "ok", answer_truncated: false,
            verdicts: [{ verdict: "sent_back", round: 1, at: "t", feedback: "again" }] }] },
        { state: "next", visit: 3, handler: "", outcome: "unfinished", started_at: "t2" },
      ],
    };
    const { client, fetchMock } = makeClient([jsonResponse(page), jsonResponse({ ...page, steps: [] })]);
    const got = await client.listWalkSteps("r_w", { limit: 2, cursor: "step_4" });
    expect(got).toEqual(page);
    expect(got.steps[0]!.members![0]!.verdicts![0]!.feedback).toBe("again");
    expect(got.steps[1]!.ended_at).toBeUndefined();
    await client.listWalkSteps("r_w");
    expect(fetchMock.mock.calls.map((c) => c[0])).toEqual([`${BASE}?limit=2&cursor=step_4`, BASE]);
  });

  it("throws NotFoundError for a walk you cannot read", async () => {
    const { client } = makeClient([jsonResponse({ code: "unknown_walk_id", error: "no walk" }, 404)]);
    await expect(client.listWalkSteps("r_x")).rejects.toBeInstanceOf(NotFoundError);
  });
});
