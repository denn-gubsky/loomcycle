import { mkdtemp, readdir, readFile, stat } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { describe, expect, it } from "vitest";

import { MAX_OPTIONS, numberedOptions, optionLabels, pickOption, recommendedEmphasis } from "../src/cards.js";
import { ConfigError, EnvReader, loadSharedConfig } from "../src/config.js";
import { Health } from "../src/health.js";
import { close, createBridgeServer, listen } from "../src/http.js";
import { gateSharedSubject, legacySubject, sharedSubject } from "../src/identity.js";
import { MessageSink, StreamSink } from "../src/renderer.js";
import { FileStore } from "../src/store.js";
import { parseCommand, splitMessage } from "../src/text.js";
import { TokenBroker } from "../src/tokens.js";
import { safeEqual } from "../src/verify.js";
import { FakeBatchPlatform, FakeLoomcycle, FakePlatform, silentLogger } from "./fakes.js";

describe("token broker", () => {
  const opts = { agent: "helper", tokenName: "test-bridge", ttlSeconds: 43200, ratePerMinute: 6, rateBurst: 10, accessMode: "isolated" as const };

  it("mints once for a burst of requests from one user", async () => {
    const lc = new FakeLoomcycle();
    const broker = new TokenBroker(lc.client("admin"), opts);
    const tokens = await Promise.all(Array.from({ length: 10 }, () => broker.tokenFor("test-u")));
    expect(new Set(tokens).size).toBe(1);
    expect(lc.mints).toHaveLength(1);
    expect(lc.callsTo("createUser")).toHaveLength(1);
  });

  it("treats an already-registered user as registered", async () => {
    const lc = new FakeLoomcycle();
    lc.existingUsers.add("test-u");
    const broker = new TokenBroker(lc.client("admin"), opts);
    await expect(broker.tokenFor("test-u")).resolves.toMatch(/^tok-/);
  });

  it("re-mints shortly before the token expires", async () => {
    const lc = new FakeLoomcycle();
    let now = 0;
    lc.now = () => now;
    lc.ttlMs = 60 * 60_000;
    const broker = new TokenBroker(lc.client("admin"), { ...opts, now: () => now });
    const first = await broker.tokenFor("test-u");
    now += 45 * 60_000;
    expect(await broker.tokenFor("test-u")).toBe(first);
    now += 6 * 60_000; // inside the 10-minute renewal window
    expect(await broker.tokenFor("test-u")).not.toBe(first);
    expect(lc.mints).toHaveLength(2);
    expect(lc.callsTo("createUser")).toHaveLength(1);
  });

  it("labels every token with the platform's name", async () => {
    const lc = new FakeLoomcycle();
    await new TokenBroker(lc.client("admin"), { ...opts, tokenName: "slack-bridge" }).tokenFor("slack-u");
    expect(lc.mints[0].opts.name).toBe("slack-bridge");
  });
});

describe("shared config", () => {
  const base = {
    LOOMCYCLE_BASE_URL: "https://loomcycle:8787/",
    LOOMCYCLE_TOKEN: "t",
    BRIDGE_AGENT: "helper",
  };

  it("reads defaults", () => {
    const r = new EnvReader(base);
    const cfg = loadSharedConfig(r, { port: 3000 });
    r.check("test-bridge");
    expect(cfg).toMatchObject({
      loomcycleBaseUrl: "https://loomcycle:8787",
      agent: "helper",
      tokenTtlSeconds: 43200,
      ratePerMinute: 6,
      rateBurst: 10,
      userAccessMode: "isolated",
      idleMinutes: 1440,
      store: "memory",
      port: 3000,
      dev: false,
    });
  });

  it("lists every problem at once, the platform's own included", () => {
    const r = new EnvReader({ BRIDGE_USER_ACCESS_MODE: "admin", BRIDGE_STORE: "redis", BRIDGE_DEV: "yes", PORT: "99999" });
    loadSharedConfig(r, { port: 3000 });
    r.required("SLACK_BOT_TOKEN");
    try {
      r.check("slack-bridge");
      expect.unreachable();
    } catch (err) {
      const e = err as ConfigError;
      expect(e).toBeInstanceOf(ConfigError);
      expect(e.problems).toEqual(
        expect.arrayContaining([
          "LOOMCYCLE_BASE_URL is required",
          "LOOMCYCLE_TOKEN is required",
          "BRIDGE_AGENT is required",
          'BRIDGE_USER_ACCESS_MODE must be one of "isolated", "tenant"',
          'BRIDGE_STORE must be "memory" or "file:<path>"',
          "BRIDGE_DEV must be 1 or 0",
          "PORT must be an integer from 1 to 65535",
          "SLACK_BOT_TOKEN is required",
        ]),
      );
    }
  });

  it("reads comma lists", () => {
    expect(new EnvReader({ X: " A, b ,," }).list("X", { lower: true })).toEqual(["a", "b"]);
    expect(new EnvReader({}).list("X")).toEqual([]);
  });
});

describe("cards", () => {
  it("reads string and object options", () => {
    expect(optionLabels(["a", { label: "b" }, { value: "c" }, 7])).toEqual(["a", "b", "c"]);
    expect(optionLabels(undefined)).toEqual([]);
  });

  it("reads an option's recommendation band, and nothing from anything but a level above 0 (RFC IQ)", () => {
    const levels = { a: 0, b: 0.01, c: 0.49, d: 0.5, e: 0.89, f: 0.9, g: 1, h: "1", i: Number.NaN, j: -1 };
    expect(Object.keys(levels).map((o) => recommendedEmphasis(levels, o))).toEqual([
      undefined, "slight", "slight", "good", "good", "strong", "strong", undefined, undefined, undefined,
    ]);
    for (const none of [undefined, null, "a", 1, {}]) expect(recommendedEmphasis(none, "a")).toBeUndefined();
    expect(recommendedEmphasis({ a: 1 }, "constructor")).toBeUndefined();
  });

  it("says in the numbered text which options are recommended, and nothing with no levels (RFC IQ)", () => {
    expect(numberedOptions(["A", "B", "C", "D"], false, { A: 1, B: 0.7, C: 0.2 })).toBe(
      "1. A (recommended)\n2. B (acceptable)\n3. C\n4. D\n\nReply with a number, or tap a button.",
    );
    expect(numberedOptions(["A"], false, {})).toBe(numberedOptions(["A"], false));
  });

  it("keeps up to twenty options (RFC HG D4)", () => {
    const many = Array.from({ length: 25 }, (_, i) => `o${i + 1}`);
    expect(optionLabels(many)).toEqual(many.slice(0, MAX_OPTIONS));
    expect(MAX_OPTIONS).toBe(20);
  });

  it("numbers the options and says how to answer", () => {
    expect(numberedOptions(["Yes", "No"], false)).toBe("1. Yes\n2. No\n\nReply with a number, or tap a button.");
    expect(numberedOptions(["Yes", "No"], true)).toBe("1. Yes\n2. No\n\nReply with a number or type your own answer, or tap a button.");
    expect(numberedOptions([], true)).toBe("");
  });

  it("picks an option by number, with a trailing dot or bracket, or by its text", () => {
    const opts = ["Yes", "No", "Maybe later"];
    expect(pickOption("1", opts)).toBe("Yes");
    expect(pickOption(" 2. ", opts)).toBe("No");
    expect(pickOption("3)", opts)).toBe("Maybe later");
    expect(pickOption("03", opts)).toBe("Maybe later");
    expect(pickOption("  maybe LATER ", opts)).toBe("Maybe later");
    for (const no of ["", "0", "4", "1.5", "-1", "1..", "1 2", "2.)", "one", "+1", "1e0", "１"]) expect(pickOption(no, opts)).toBeUndefined();
  });

  it("tries an out-of-range number as an option's text", () => {
    expect(pickOption("10", ["10", "20"])).toBe("10");
    // In range, the number wins over an option of the same text.
    expect(pickOption("1", ["2", "1"])).toBe("2");
  });

  it("reads a long reply in linear time", () => {
    const start = Date.now();
    expect(pickOption(`${"9".repeat(100_000)}.`, ["a"])).toBeUndefined();
    expect(pickOption(`${" ".repeat(100_000)}x`, ["a"])).toBeUndefined();
    expect(Date.now() - start).toBeLessThan(1000);
  });
});

describe("identity", () => {
  it("names a shared conversation by its parts, the same way every time", () => {
    const a = sharedSubject("slack", "T1", "C1");
    expect(a).toMatch(/^slack-conv-[0-9a-f]{32}$/);
    expect(sharedSubject("slack", "T1", "C1")).toBe(a);
    expect(sharedSubject("slack", "T1", "C2")).not.toBe(a);
    // The prefix keeps platforms apart even for equal parts.
    expect(sharedSubject("telegram", "T1", "C1").startsWith("telegram-conv-")).toBe(true);
  });

  // The token-mode subject of a gate subject: the rule loomcycle's
  // legacy_subject_prefix links users by, so the two must agree.
  it("names a gate subject's token-mode subject", () => {
    expect(legacySubject("telegram", "telegram:42")).toBe("telegram-42");
    expect(legacySubject("slack", "slack:t1:u1")).toBe("slack-t1-u1");
    expect(legacySubject("telegram", gateSharedSubject("tg", "-100"))).toBe(sharedSubject("telegram", "-100"));
    expect(legacySubject("telegram", "telegram-42")).toBeUndefined();
    expect(legacySubject("telegram", ":42")).toBeUndefined();
    expect(legacySubject("telegram", "telegram:")).toBeUndefined();
  });
});

describe("text", () => {
  it("recognises only whole-message commands", () => {
    expect(parseCommand(" /NEW ")).toBe("new");
    expect(parseCommand("/new please")).toBeUndefined();
  });

  it("splits long text at line breaks", () => {
    const parts = splitMessage("aaaa\nbbbb\ncccc", 10);
    expect(parts).toEqual(["aaaa\nbbbb", "cccc"]);
    expect(splitMessage("x".repeat(25), 10)).toEqual(["x".repeat(10), "x".repeat(10), "x".repeat(5)]);
  });
});

// An agent writes a line, calls a tool, then writes on. Each run of text is its
// own paragraph; appended as they come, "searching.Good results." ran together.
describe("text around a tool call", () => {
  const ref = { conversation: "c1" };

  async function drive(sink: StreamSink<typeof ref> | MessageSink<typeof ref>, steps: Array<string | { tool: string }>) {
    for (const s of steps) {
      if (typeof s === "string") await sink.text(s);
      else sink.tool(s.tool);
    }
    await sink.finish();
  }

  const steps = [{ tool: "Memory" }, "Let me search.", { tool: "WebSearch" }, "Good ", "results.", { tool: "WebFetch" }, "Here's the digest:\n\n", { tool: "Read" }, "Done."];
  const want = "Let me search.\n\nGood results.\n\nHere's the digest:\n\nDone.";

  it("starts a new paragraph after a tool in a streamed answer", async () => {
    const platform = new FakePlatform();
    await drive(new StreamSink(() => platform.createStream(), platform, ref, { stopPollMs: 60_000 }), steps);
    expect(platform.streams).toHaveLength(1);
    expect(platform.streams[0].text).toBe(want);
  });

  it("starts a new paragraph after a tool in a sent answer", async () => {
    const platform = new FakeBatchPlatform();
    await drive(new MessageSink(platform, ref, { typingEveryMs: 60_000 }), steps);
    expect(platform.messages()).toEqual([want]);
  });

  it("adds no second break before a notice, which brings its own", async () => {
    const platform = new FakeBatchPlatform();
    const sink = new MessageSink(platform, ref, { typingEveryMs: 60_000 });
    await sink.text("Searching.");
    sink.tool();
    await sink.notice("Close to the budget.");
    await sink.finish();
    expect(platform.messages()).toEqual(["Searching.\n\n_Close to the budget._"]);
  });
});

describe("a model call that broke and is sent again", () => {
  const ref = { conversation: "c" };
  const drive = async (sink: MessageSink<typeof ref> | StreamSink<typeof ref>) => {
    await sink.text("Kept. ");
    sink.settle();
    await sink.startOver(); // nothing shown since: nothing to say
    await sink.text("Cut ha");
    await sink.startOver();
    await sink.text("Whole.");
    await sink.finish();
  };

  it("leaves the cut text out of a sent answer", async () => {
    const platform = new FakeBatchPlatform();
    await drive(new MessageSink(platform, ref, { typingEveryMs: 60_000 }));
    expect(platform.messages()).toEqual(["Kept. Whole."]);
  });

  it("says so in a streamed answer, which cannot be taken back", async () => {
    const platform = new FakePlatform();
    await drive(new StreamSink(() => platform.createStream(), platform, ref, { stopPollMs: 60_000 }));
    expect(platform.streams[0].text).toBe(
      "Kept. Cut ha\n\n_The answer was interrupted; it starts again below._\n\nWhole.",
    );
  });
});

describe("file store", () => {
  it("survives a restart and keeps the file private", async () => {
    const dir = await mkdtemp(path.join(os.tmpdir(), "bridge-core-"));
    const file = path.join(dir, "conversations.json");
    const a = new FileStore<{ chat: string }>(file);
    await a.put({
      conversationId: "c1",
      scope: "personal",
      ref: { chat: "c1" },
      ownerSubject: "test-u",
      ownerName: "U",
      runSubject: "test-u",
      runName: "U",
      sessionId: "s1",
      lastActivityAt: 5,
    });
    const b = new FileStore<{ chat: string }>(file);
    expect((await b.get("c1"))?.sessionId).toBe("s1");
    expect((await b.get("c1"))?.ref).toEqual({ chat: "c1" });
    expect((await stat(file)).mode & 0o777).toBe(0o600);
    expect(JSON.parse(await readFile(file, "utf8"))).toHaveLength(1);
  });
});

describe("safeEqual", () => {
  it("matches only equal values, and never a missing one", () => {
    expect(safeEqual("abc", "abc")).toBe(true);
    expect(safeEqual("abc", "abd")).toBe(false);
    expect(safeEqual("abc", "abcd")).toBe(false);
    expect(safeEqual(undefined, "abc")).toBe(false);
    expect(safeEqual(undefined, undefined)).toBe(false);
  });
});

describe("http listener", () => {
  async function serve(maxBodyBytes?: number) {
    const health = new Health("test", () => Date.parse("2026-10-18T00:00:00Z"));
    let seen: Buffer | undefined;
    const server = createBridgeServer({
      routes: {
        "POST /hook": async (req) => {
          seen = req.body;
          return { status: 200, body: { ok: true, q: req.query.get("q") } };
        },
        "POST /boom": async () => {
          throw new Error("the secret is hunter2");
        },
      },
      health,
      log: silentLogger,
      maxBodyBytes,
    });
    await listen(server, 0, "127.0.0.1");
    const addr = server.address();
    if (!addr || typeof addr === "string") throw new Error("no address");
    return { base: `http://127.0.0.1:${addr.port}`, server, health, seen: () => seen };
  }

  it("hands a route the exact bytes, before anything parses them", async () => {
    const s = await serve();
    try {
      const raw = '{"b":1,  "a":2}';
      const res = await fetch(`${s.base}/hook?q=1`, { method: "POST", body: raw, headers: { "content-type": "application/json" } });
      expect(await res.json()).toEqual({ ok: true, q: "1" });
      expect(s.seen()?.toString("utf8")).toBe(raw);
    } finally {
      await close(s.server);
    }
  });

  it("refuses a body over the limit with 413", async () => {
    const s = await serve(16);
    try {
      const res = await fetch(`${s.base}/hook`, { method: "POST", body: "x".repeat(64) });
      expect(res.status).toBe(413);
      expect(s.seen()).toBeUndefined();
    } finally {
      await close(s.server);
    }
  });

  it("answers 404 for an unknown route, and 500 without detail when a route throws", async () => {
    const s = await serve();
    try {
      expect((await fetch(`${s.base}/nope`, { method: "POST" })).status).toBe(404);
      expect((await fetch(`${s.base}/hook`)).status).toBe(404);
      const boom = await fetch(`${s.base}/boom`, { method: "POST" });
      expect(boom.status).toBe(500);
      expect(await boom.text()).not.toContain("hunter2");
    } finally {
      await close(s.server);
    }
  });

  it("serves /healthz with times only", async () => {
    const s = await serve();
    try {
      s.health.inbound();
      const body = (await (await fetch(`${s.base}/healthz`)).json()) as Record<string, unknown>;
      expect(Object.keys(body).sort()).toEqual(["last_inbound_at", "last_loomcycle_at", "last_outbound_at", "ok", "platform", "started_at"]);
      expect(body).toMatchObject({ ok: true, platform: "test", last_inbound_at: "2026-10-18T00:00:00.000Z", last_outbound_at: null });
    } finally {
      await close(s.server);
    }
  });
});

describe("the core is a core", () => {
  // Only loomcycle's client and node built-ins: a platform SDK in here would
  // make every bridge install it.
  it("imports no platform SDK", async () => {
    const dir = path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "src");
    const imports = new Set<string>();
    for (const f of await readdir(dir)) {
      const src = await readFile(path.join(dir, f), "utf8");
      for (const m of src.matchAll(/from\s+"([^"]+)"/g)) imports.add(m[1]);
    }
    const external = [...imports].filter((i) => !i.startsWith("./") && !i.startsWith("node:"));
    expect(external.sort()).toEqual(["@loomcycle/client"]);
  });
});
