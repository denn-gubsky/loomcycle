// adapters/ts/tests/file-stored.test.ts — a file the File tool wrote into a
// named volume is reported on the run's stream with where it went and the
// route to fetch it (RFC HS S3). Typed end to end: `npm run typecheck:tests`
// fails if the union cannot name the event or the payload lacks a field.

import { describe, expect, it } from "vitest";

import { makeClient, sseResponse } from "./helpers.js";
import type { AgentEvent, EventType, FileCapturedInfo } from "../src/index.js";

describe("file_stored on a run's stream", () => {
  it("is delivered with the volume copy, its digest and its download route", async () => {
    const stored: FileCapturedInfo = {
      ref: "volume:docs:board/minutes.pdf",
      media_type: "application/pdf",
      size: 48211,
      sha256: "cd34",
      origin: "",
      run_id: "r_1",
      volume: "docs",
      path: "board/minutes.pdf",
      from: "volume:inbox:rendered/minutes.pdf",
      op: "keep",
      download_path: "/v1/volumes/docs/files/board/minutes.pdf",
    };
    const { client } = makeClient([
      sseResponse([
        'event: agent\ndata: {"agent_id":"a_1","run_id":"r_1","session_id":"s1"}\n\n',
        `event: file_stored\ndata: ${JSON.stringify({ type: "file_stored", file: stored })}\n\n`,
      ]),
    ]);
    const seen: AgentEvent[] = [];
    for await (const ev of client.streamRunByID("r_1")) {
      seen.push(ev);
    }

    const name: EventType = "file_stored";
    const got = seen.filter((ev) => ev.type === name).map((ev) => ev.file);
    expect(got).toEqual([stored]);
    // Not a file_captured: a client building inbox links from those never
    // sees this one.
    expect(seen.some((ev) => ev.type === "file_captured")).toBe(false);
  });

  it("delivers a folder copy's summary with more_files", async () => {
    const summary: FileCapturedInfo = {
      ref: "volume:docs:in/batch/",
      media_type: "",
      size: 9000,
      sha256: "",
      origin: "",
      run_id: "r_1",
      volume: "docs",
      path: "in/batch",
      from: "volume:inbox:batch/",
      op: "copy",
      more_files: 250,
    };
    const { client } = makeClient([
      sseResponse([
        'event: agent\ndata: {"agent_id":"a_1","run_id":"r_1","session_id":"s1"}\n\n',
        `event: file_stored\ndata: ${JSON.stringify({ type: "file_stored", file: summary })}\n\n`,
      ]),
    ]);
    const seen: AgentEvent[] = [];
    for await (const ev of client.streamRunByID("r_1")) {
      seen.push(ev);
    }
    const got = seen.filter((ev) => ev.type === "file_stored").map((ev) => ev.file);
    expect(got).toEqual([summary]);
    expect(got[0]?.more_files).toBe(250);
  });
});
