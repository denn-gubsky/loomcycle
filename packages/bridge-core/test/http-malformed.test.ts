// A request nobody authenticated must never end the bridge process. These
// write raw bytes, because fetch and node:http refuse to send such targets.

import type http from "node:http";
import net, { type AddressInfo } from "node:net";

import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { Health } from "../src/health.js";
import { close, createBridgeServer, listen, type RawResponse, type Route } from "../src/http.js";
import type { Logger } from "../src/ports.js";

/** raw sends bytes on a new connection and returns what came back. A server
 *  that never answers fails here, not at the suite's timeout. */
function raw(port: number, bytes: string): Promise<string> {
  return new Promise((resolve, reject) => {
    const sock = net.connect(port, "127.0.0.1", () => sock.write(bytes));
    let got = "";
    sock.setEncoding("utf8");
    sock.setTimeout(2_000, () => sock.destroy(new Error(`no answer to ${JSON.stringify(bytes)}`)));
    sock.on("data", (d) => (got += d));
    sock.on("error", reject);
    sock.on("close", () => resolve(got));
  });
}

const request = (method: string, target: string) => `${method} ${target} HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\nContent-Length: 0\r\n\r\n`;
const statusOf = (answer: string) => Number(answer.split(" ")[1]);

describe("http listener against hostile requests", () => {
  let server: http.Server;
  let port: number;
  const errors: Array<{ msg: string; fields: unknown }> = [];
  // What would have ended the process: a throw in a listener, or a rejection
  // nobody handles. Caught here so the test names it instead of dying of it.
  const fatal: unknown[] = [];
  const onFatal = (err: unknown) => void fatal.push(err);
  let others: { exception: NodeJS.UncaughtExceptionListener[]; rejection: NodeJS.UnhandledRejectionListener[] };

  const circular: Record<string, unknown> = {};
  circular.self = circular;

  beforeEach(async () => {
    errors.length = 0;
    fatal.length = 0;
    others = { exception: process.listeners("uncaughtException"), rejection: process.listeners("unhandledRejection") };
    process.removeAllListeners("uncaughtException").removeAllListeners("unhandledRejection");
    process.on("uncaughtException", onFatal).on("unhandledRejection", onFatal);
    const log: Logger = { info() {}, warn() {}, error: (msg, fields) => void errors.push({ msg, fields }) };
    server = createBridgeServer({
      routes: {
        "POST /hook": async () => ({ status: 200, body: "ok" }),
        // Not an async function, so it throws instead of rejecting.
        "POST /throws": (() => {
          throw new Error("the secret is hunter2");
        }) as Route,
        "POST /unserialisable": async () => ({ status: 200, body: circular }),
        "POST /bad-header": async () => ({ status: 200, headers: { "x-echo": "a\r\nb" } }),
        "POST /nothing": async () => undefined as unknown as RawResponse,
      },
      health: new Health("test"),
      log,
    });
    await listen(server, 0, "127.0.0.1");
    port = (server.address() as AddressInfo).port;
  });

  afterEach(async () => {
    server.closeAllConnections();
    await close(server);
    process.off("uncaughtException", onFatal).off("unhandledRejection", onFatal);
    for (const l of others.exception) process.on("uncaughtException", l);
    for (const l of others.rejection) process.on("unhandledRejection", l);
  });

  async function stillServes() {
    await new Promise((r) => setImmediate(r)); // an unhandled rejection is reported after the microtasks
    expect(fatal).toEqual([]);
    expect(statusOf(await raw(port, request("GET", "/healthz")))).toBe(200);
  }

  it.each(["//", "///", "//?x=1", "//:80", "//[::1", "//a:99999/", "//%zz/", "/\\", "http://", "http://a:b/"])(
    "answers 400 to the target %s and keeps serving",
    async (target) => {
      for (const method of ["GET", "POST"]) {
        const answer = await raw(port, request(method, target)).catch((err: Error) => err.message);
        expect(fatal).toEqual([]);
        expect(statusOf(answer)).toBe(400);
      }
      await stillServes();
      // Anyone can send these, so they must not fill the log.
      expect(errors).toEqual([]);
    },
  );

  it.each(["/throws", "/unserialisable", "/bad-header", "/nothing"])("answers 500 when handling %s throws, and keeps serving", async (path) => {
    const answer = await raw(port, request("POST", path)).catch((err: Error) => err.message);
    expect(fatal).toEqual([]);
    expect(statusOf(answer)).toBe(500);
    expect(answer).not.toContain("hunter2");
    expect(errors).toEqual([{ msg: "request failed", fields: { path, error: expect.any(String) } }]);
    await stillServes();
  });

  it("keeps serving after a sender hangs up in the middle of a body", async () => {
    for (const path of ["/hook", "/nope"]) {
      await new Promise<void>((resolve) => {
        const sock = net.connect(port, "127.0.0.1", () => {
          sock.write(`POST ${path} HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\nabc`, () => sock.resetAndDestroy());
        });
        sock.on("error", () => undefined);
        sock.on("close", () => resolve());
      });
    }
    await stillServes();
  });
});
