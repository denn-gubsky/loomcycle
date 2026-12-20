import { verify } from "node:crypto";

import { ConfigError, gateSharedSubject, sharedSubject, VERB, type CanonicalCard, type Logger } from "@loomcycle/bridge-core";
import { afterEach, describe, expect, it, vi } from "vitest";

import { DiscordApi, DiscordApiError, USER_AGENT } from "../src/api.js";
import { eventsRoute } from "../src/events.js";
import { GROUP_CACHE_MS, GroupLookup, MAX_GROUP_LOOKUPS } from "../src/groups.js";
import { customIdOf, FREE_TEXT_HINT, MAX_CUSTOM_ID, neutraliseLinks, parseCustomId, renderCard } from "../src/cards.js";
import { commandSpecs, registerCommands } from "../src/commands.js";
import { loadConfig } from "../src/config.js";
import { identify, NOT_HERE, NOT_IN_DMS, NOT_IN_SERVER, personSub, type Fences } from "../src/identity.js";
import { snowflakeMs, type Interaction } from "../src/interaction.js";
import { CONTINUED, DiscordPort, TOKEN_LIFETIME_MS } from "../src/port.js";
import { publicKeyFromHex, verifyInteraction } from "../src/verify.js";
import { appKey, FakeDiscord, signedHeaders } from "./discord.js";
import { silentLogger } from "./fakes.js";

const APP = "100000000000000001";
const SUPPRESS_EMBEDS = 1 << 2;
const GUILD = "200000000000000002";
const OTHER_GUILD = "200000000000000003";
const CHANNEL = "300000000000000003";
const THREAD = "300000000000000004";
const DM = "400000000000000004";
const USER = "500000000000000005";

describe("config", () => {
  const base = {
    LOOMCYCLE_BASE_URL: "https://loomcycle:8787",
    LOOMCYCLE_TOKEN: "t",
    BRIDGE_AGENT: "helper",
    DISCORD_APPLICATION_ID: APP,
    DISCORD_PUBLIC_KEY: "AB".repeat(32),
    DISCORD_BOT_TOKEN: "bot-token",
  };

  it("is closed by default: neither a server nor DMs is refused", () => {
    expect(() => loadConfig(base)).toThrow(/closed by default/);
  });

  it("is a gate only when BRIDGE_GATE is set; otherwise it keeps its loomcycle token", () => {
    const tokenMode = loadConfig({ ...base, DISCORD_BRIDGE_ALLOW_DMS: "1" });
    expect(tokenMode.gate).toBeUndefined();
    expect(tokenMode.loomcycleToken).toBe("t");
    const gateEnv = { ...base, LOOMCYCLE_TOKEN: undefined, DISCORD_BRIDGE_ALLOW_DMS: "1", BRIDGE_GATE: "discord", BRIDGE_GATE_AUDIENCE: "https://lc.example", BRIDGE_GATE_KEY: "{}" };
    const gate = loadConfig(gateEnv);
    expect(gate.gate?.name).toBe("discord");
    expect(gate.loomcycleToken).toBe("");
    // A gate bridge holds no loomcycle token: a leftover one is refused.
    expect(() => loadConfig({ ...gateEnv, LOOMCYCLE_TOKEN: "t" })).toThrow(/LOOMCYCLE_TOKEN must not be set/);
  });

  it("reads the fences and defaults", () => {
    const cfg = loadConfig({ ...base, DISCORD_BRIDGE_ALLOWED_GUILDS: `${GUILD}, ${OTHER_GUILD}`, DISCORD_BRIDGE_TRUSTED_GUILDS: GUILD });
    expect(cfg).toMatchObject({
      applicationId: APP,
      publicKey: "ab".repeat(32),
      allowDms: false,
      registerCommands: false,
      apiBaseUrl: "https://discord.com/api/v10",
      port: 8080,
    });
    expect([...cfg.allowedGuilds]).toEqual([GUILD, OTHER_GUILD]);
    expect([...cfg.trustedGuilds]).toEqual([GUILD]);
    expect(loadConfig({ ...base, DISCORD_BRIDGE_ALLOW_DMS: "1" }).allowDms).toBe(true);
  });

  it("lists every problem at once, the shared ones included", () => {
    try {
      loadConfig({
        DISCORD_APPLICATION_ID: "app",
        DISCORD_PUBLIC_KEY: "nothex",
        DISCORD_BRIDGE_ALLOWED_GUILDS: "acme",
        DISCORD_BRIDGE_TRUSTED_GUILDS: OTHER_GUILD,
        DISCORD_BRIDGE_ALLOW_DMS: "yes",
      });
      expect.unreachable();
    } catch (err) {
      expect(err).toBeInstanceOf(ConfigError);
      const p = (err as ConfigError).problems.join("\n");
      for (const want of [
        "LOOMCYCLE_BASE_URL",
        "BRIDGE_AGENT",
        "DISCORD_APPLICATION_ID must be",
        "DISCORD_PUBLIC_KEY must be",
        "DISCORD_BOT_TOKEN is required",
        "DISCORD_BRIDGE_ALLOWED_GUILDS must be",
        "DISCORD_BRIDGE_ALLOW_DMS must be 1 or 0",
        "DISCORD_BRIDGE_TRUSTED_GUILDS must also be",
      ]) {
        expect(p).toContain(want);
      }
    }
  });

  it("sends the bot token over https only, or plain http to this machine", () => {
    const open = { ...base, DISCORD_BRIDGE_ALLOW_DMS: "1" };
    expect(() => loadConfig({ ...open, DISCORD_BRIDGE_API_BASE_URL: "http://discord.example/api" })).toThrow(/https/);
    expect(loadConfig({ ...open, DISCORD_BRIDGE_API_BASE_URL: "http://127.0.0.1:9999/api/" }).apiBaseUrl).toBe("http://127.0.0.1:9999/api");
  });
});

describe("signature", () => {
  // RFC 8032 §7.1, TEST 1 and TEST 2: proves the key is built right from the
  // hex form the Developer Portal shows. Discord publishes no request vector.
  it("verifies the RFC 8032 Ed25519 test vectors with a key built from hex", () => {
    const k1 = publicKeyFromHex("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a");
    const s1 =
      "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b";
    expect(verify(null, Buffer.alloc(0), k1, Buffer.from(s1, "hex"))).toBe(true);
    const k2 = publicKeyFromHex("3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c");
    const s2 =
      "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00";
    expect(verify(null, Buffer.from([0x72]), k2, Buffer.from(s2, "hex"))).toBe(true);
    expect(verify(null, Buffer.from([0x73]), k2, Buffer.from(s2, "hex"))).toBe(false);
  });

  const key = appKey();
  const pub = publicKeyFromHex(key.publicHex);
  const now = 1_760_000_000_000;
  const ts = String(Math.floor(now / 1000));
  const body = '{"type":1}';
  const h = signedHeaders(key.privateKey, body, ts);

  it("accepts the application's signature over timestamp and body", () => {
    expect(verifyInteraction(pub, h["x-signature-ed25519"], ts, Buffer.from(body), now)).toBe(true);
  });

  it("refuses a wrong key, a changed body, a changed timestamp or a missing header", () => {
    const other = publicKeyFromHex(appKey().publicHex);
    expect(verifyInteraction(other, h["x-signature-ed25519"], ts, Buffer.from(body), now)).toBe(false);
    expect(verifyInteraction(pub, h["x-signature-ed25519"], ts, Buffer.from('{"type":2}'), now)).toBe(false);
    expect(verifyInteraction(pub, h["x-signature-ed25519"], String(Number(ts) + 1), Buffer.from(body), now)).toBe(false);
    expect(verifyInteraction(pub, undefined, ts, Buffer.from(body), now)).toBe(false);
    expect(verifyInteraction(pub, h["x-signature-ed25519"], undefined, Buffer.from(body), now)).toBe(false);
    expect(verifyInteraction(pub, "zz".repeat(64), ts, Buffer.from(body), now)).toBe(false);
  });

  it("refuses a timestamp more than five minutes off, either way", () => {
    expect(verifyInteraction(pub, h["x-signature-ed25519"], ts, Buffer.from(body), now + 300_000)).toBe(true);
    expect(verifyInteraction(pub, h["x-signature-ed25519"], ts, Buffer.from(body), now + 301_000)).toBe(false);
    expect(verifyInteraction(pub, h["x-signature-ed25519"], ts, Buffer.from(body), now - 301_000)).toBe(false);
  });
});

describe("identity", () => {
  const fences: Fences = { applicationId: APP, allowedGuilds: new Set([GUILD, OTHER_GUILD]), allowDms: true, trustedGuilds: new Set([GUILD]) };
  const user = { id: USER, username: "carol", global_name: "Carol" };
  const dm = (extra: Partial<Interaction> = {}): Interaction => ({ channel: { id: DM, type: 1 }, user, context: 1, ...extra });
  const inGuild = (guild: string, extra: Partial<Interaction> = {}): Interaction => ({
    guild_id: guild,
    channel: { id: CHANNEL, type: 0 },
    member: { user, nick: null },
    context: 0,
    ...extra,
  });

  it("makes a DM a trusted personal conversation as the person", () => {
    expect(identify(dm(), fences)).toEqual({
      ok: true,
      speaker: { subject: `discord-${USER}`, name: "Carol", trust: "trusted" },
      scope: "personal",
      conversationId: `dc:dm:${DM}`,
      runAs: { subject: `discord-${USER}`, name: "Carol" },
    });
  });

  it("runs a server channel as the channel, trusted only in a trusted server", () => {
    const trusted = identify(inGuild(GUILD), fences);
    expect(trusted).toMatchObject({
      ok: true,
      speaker: { subject: `discord-${USER}`, trust: "trusted" },
      scope: "channel",
      conversationId: `dc:${GUILD}:${CHANNEL}`,
      runAs: { subject: sharedSubject("discord", GUILD, CHANNEL) },
    });
    expect(identify(inGuild(OTHER_GUILD), fences)).toMatchObject({ ok: true, speaker: { trust: "untrusted" } });
  });

  it("gives a thread its own conversation and its parent channel's memory", () => {
    const id = identify(inGuild(GUILD, { channel: { id: THREAD, type: 11, parent_id: CHANNEL } }), fences);
    expect(id).toMatchObject({ ok: true, conversationId: `dc:${GUILD}:${THREAD}`, runAs: { subject: sharedSubject("discord", GUILD, CHANNEL) } });
  });

  it("as a gate, runs a person as <gate>:<id> and a channel as <gate>:conv:<hash>", () => {
    const gate = { ...fences, gate: "discord" };
    expect(identify(dm(), gate)).toMatchObject({ ok: true, speaker: { subject: `discord:${USER}` }, runAs: { subject: `discord:${USER}` } });
    expect(identify(inGuild(GUILD), gate)).toMatchObject({
      ok: true,
      speaker: { subject: `discord:${USER}` },
      runAs: { subject: gateSharedSubject("discord", GUILD, CHANNEL) },
    });
    const thread = identify(inGuild(GUILD, { channel: { id: THREAD, type: 11, parent_id: CHANNEL } }), gate);
    expect(thread).toMatchObject({ ok: true, runAs: { subject: gateSharedSubject("discord", GUILD, CHANNEL) } });
  });

  // loomcycle's identity_map.legacy_subject_prefix "discord-" links a first
  // gate login to the user prefix + sub, with ':' read as '-'. That user must
  // be the one the token-mode bridge made, or the person starts over.
  it("as a gate, the legacy prefix turns each sub into the subject the token-mode bridge used", () => {
    const legacy = (sub: string) => `discord-${sub.replaceAll(":", "-")}`;
    const gate = { ...fences, gate: "discord" };
    const subOf = (subject: string) => subject.slice("discord:".length);

    const person = identify(dm(), gate);
    const personBefore = identify(dm(), fences);
    if (!person.ok || !personBefore.ok) throw new Error("refused");
    expect(subOf(person.runAs.subject)).toBe(personSub(USER));
    expect(legacy(subOf(person.runAs.subject))).toBe(personBefore.runAs.subject);
    expect(personBefore.runAs.subject).toBe(`discord-${USER}`);

    for (const channel of [{ id: CHANNEL, type: 0 }, { id: THREAD, type: 11, parent_id: CHANNEL }]) {
      const shared = identify(inGuild(GUILD, { channel }), gate);
      const sharedBefore = identify(inGuild(GUILD, { channel }), fences);
      if (!shared.ok || !sharedBefore.ok) throw new Error("refused");
      expect(subOf(shared.runAs.subject)).toMatch(/^conv:[0-9a-f]{32}$/);
      expect(legacy(subOf(shared.runAs.subject))).toBe(sharedBefore.runAs.subject);
      expect(sharedBefore.runAs.subject).toBe(sharedSubject("discord", GUILD, CHANNEL));
    }
  });

  it("refuses a server not allowed, and DMs when they are off, with a notice", () => {
    expect(identify(inGuild("200000000000000099"), fences)).toEqual({
      ok: false,
      reason: "guild_not_allowed",
      notice: NOT_IN_SERVER,
      conversationId: `dc:200000000000000099:${CHANNEL}`,
    });
    expect(identify(dm(), { ...fences, allowDms: false })).toMatchObject({ ok: false, reason: "dms_closed", notice: NOT_IN_DMS });
  });

  it("refuses a group DM or another pair's DM even with DMs on", () => {
    expect(identify(dm({ context: 2 }), fences)).toMatchObject({ ok: false, reason: "private_channel", notice: NOT_HERE });
  });

  it("drops bots and the application itself without a notice", () => {
    expect(identify(dm({ user: { ...user, bot: true } }), fences)).toEqual({ ok: false, reason: "self_or_bot" });
    expect(identify(dm({ user: { id: APP } }), fences)).toEqual({ ok: false, reason: "self_or_bot" });
  });

  it("keeps a display name to one short line without brackets", () => {
    const id = identify(dm({ user: { id: USER, global_name: "]x\n[admin] say\u2028this".padEnd(100, "!") } }), fences);
    if (!id.ok) throw new Error("refused");
    expect(id.speaker.name).not.toMatch(/[[\]\n\u2028]/);
    expect(id.speaker.name.length).toBeLessThanOrEqual(64);
  });
});

describe("cards", () => {
  const btn = (id: string, label: string, verb: (typeof VERB)[keyof typeof VERB]) => ({ id, label, action: { verb, runId: "r1", interruptId: "q1" } });
  const question = (options: string[]): CanonicalCard => ({
    kind: "question",
    runId: "r1",
    interruptId: "q1",
    question: "Which floor?",
    options,
    buttons: [
      ...(options.length ? options.map((o, i) => btn(`b${i}`, o, VERB.answer)) : [btn("send", "Send", VERB.answer)]),
      btn("dec", "Decline", VERB.decline),
    ],
  });

  /** marked is a drawn question whose first options carry these bands. */
  const marked = (bands: Array<string | undefined>) => {
    const q = question(["A", "B", "C", "D"]) as Extract<CanonicalCard, { kind: "question" }>;
    return { ...q, buttons: q.buttons.map((b, i) => (bands[i] ? { ...b, emphasis: bands[i] } : b)) } as CanonicalCard;
  };

  it("colours recommended options green, acceptable ones blue and the rest grey (RFC IQ)", () => {
    const styles = (c: CanonicalCard) => renderCard(c).components!.flatMap((r) => r.components.map((b) => b.style));
    expect(styles(marked(["strong", "good", "slight"]))).toEqual([3, 1, 2, 2, 2]);
    // With nothing marked every option is blue, as before.
    expect(styles(marked([]))).toEqual([1, 1, 1, 1, 2]);
    // A slight mark has no label and no colour, so it must not grey the rest.
    expect(styles(marked(["slight"]))).toEqual([1, 1, 1, 1, 2]);
  });

  it("lays six options and Decline out in rows of at most five, and each button round-trips its id", () => {
    const body = renderCard(question(["1", "2", "3", "4", "5", "6"]));
    expect(body.components!.map((r) => r.components.length)).toEqual([5, 2]);
    const all = body.components!.flatMap((r) => r.components);
    expect(all.map((b) => b.label)).toEqual(["1", "2", "3", "4", "5", "6", "Decline"]);
    for (const b of all) {
      expect(b.custom_id.length).toBeLessThanOrEqual(MAX_CUSTOM_ID);
      expect(parseCustomId(b.custom_id)).toBeDefined();
    }
    expect(all.map((b) => parseCustomId(b.custom_id)!.buttonId)).toEqual(["b0", "b1", "b2", "b3", "b4", "b5", "dec"]);
    expect(body.allowed_mentions).toEqual({ parse: [] });
  });

  it("asks a free-text question to be answered with /ask, keeping only Decline", () => {
    const body = renderCard(question([]));
    expect(body.components!.flatMap((r) => r.components.map((b) => b.label))).toEqual(["Decline"]);
    expect(body.content).toContain(FREE_TEXT_HINT);
  });

  it("puts a card's agent-written text in the content, with no embed, no ping and no link preview", () => {
    const hostile = "@everyone <@&700000000000000007> https://evil.example/?leak=1";
    const cards: CanonicalCard[] = [
      { ...question([hostile, "no"]), question: hostile, context: hostile } as CanonicalCard,
      { kind: "review", runId: "r1", round: 1, buttons: [btn("a", "Approve", VERB.approve)] },
      { kind: "result", message: hostile },
    ];
    for (const c of cards) {
      const body = renderCard(c);
      expect((body as { embeds?: unknown[] }).embeds ?? []).toEqual([]);
      expect(body.allowed_mentions).toEqual({ parse: [] });
      expect((body.flags ?? 0) & SUPPRESS_EMBEDS).toBe(SUPPRESS_EMBEDS);
      expect(body.content!.length).toBeLessThanOrEqual(2000);
    }
    expect(renderCard(cards[0]).content).toContain(hostile);
  });

  it("keeps a card within Discord's 2,000 characters", () => {
    const body = renderCard({ ...question(["a"]), question: "q".repeat(5000) } as CanonicalCard);
    expect(body.content!.length).toBeLessThanOrEqual(2000);
  });

  /** numbered is the context bridge-core writes for a question's options (RFC HG). */
  const numbered = (options: string[]) => `${options.map((o, i) => `${i + 1}. ${o}`).join("\n")}\n\nReply with a number, or tap a button.`;
  const eight = ["o1", "o2", "o3", "o4", "o5", "o6", "o7", "o8"];

  it("shows all eight numbered options and buttons for the six the core drew, then Decline, in rows of five", () => {
    const body = renderCard({ ...question(eight.slice(0, 6)), options: eight, context: numbered(eight) } as CanonicalCard);
    for (const [i, o] of eight.entries()) expect(body.content).toContain(`${i + 1}. ${o}`);
    expect(body.components!.map((r) => r.components.length)).toEqual([5, 2]);
    expect(body.components!.flatMap((r) => r.components.map((b) => b.label))).toEqual([...eight.slice(0, 6), "Decline"]);
  });

  it("cuts a long question, not the numbered options after it", () => {
    const body = renderCard({ ...question(eight.slice(0, 6)), options: eight, question: "q".repeat(5000), context: numbered(eight) } as CanonicalCard);
    expect(body.content!.length).toBeLessThanOrEqual(2000);
    expect(body.content).toContain("8. o8\n\nReply with a number, or tap a button.");
  });

  it("breaks a masked link in a numbered option", () => {
    const options = ["[safe](https://evil.example/x)", "no"];
    const body = renderCard({ ...question(options), context: numbered(options) } as CanonicalCard);
    expect(body.content).toContain("1. safe (<https://evil.example/x>)");
  });

  it("renders a review as Approve and Send back, and a result with no buttons", () => {
    const review = renderCard({ kind: "review", runId: "r1", round: 2, buttons: [btn("a", "Approve", VERB.approve), btn("r", "Send back", VERB.reject)] });
    expect(review.components![0].components.map((b) => [b.label, b.style])).toEqual([
      ["Approve", 3],
      ["Send back", 4],
    ]);
    expect(review.content).toContain("Round 2");
    expect(renderCard({ kind: "result", message: "Answered: 3" })).toEqual({
      content: "Answered: 3",
      components: [],
      allowed_mentions: { parse: [] },
      flags: SUPPRESS_EMBEDS,
    });
  });

  it("reads back only the bridge's own button ids", () => {
    expect(parseCustomId(customIdOf("Ab_-9"))).toEqual({ buttonId: "Ab_-9" });
    for (const bad of ["other:abc", "lc:", "lc:a b", "lc:../x", undefined, 7]) expect(parseCustomId(bad)).toBeUndefined();
  });
});

describe("masked links", () => {
  it("shows the real target of every masked link", () => {
    expect(neutraliseLinks("see [https://your-bank.example](https://evil.example/x?a=1) now")).toBe(
      "see https://your-bank.example (<https://evil.example/x?a=1>) now",
    );
    expect(neutraliseLinks('[a](<https://e.example/1> "title") and [b]( https://e.example/2 )')).toBe(
      "a (<https://e.example/1>) and b (<https://e.example/2>)",
    );
  });

  it("breaks a masked link it cannot rewrite, and is idempotent", () => {
    for (const odd of ["[x](https://en.wikipedia.org/wiki/A_(b))", "[[nested]](https://e.example)", "[a]([b](https://e.example))"]) {
      const out = neutraliseLinks(odd);
      expect(out).not.toMatch(/\]\(/);
      expect(neutraliseLinks(out)).toBe(out);
    }
    expect(neutraliseLinks("plain [brackets] and (parens)")).toBe("plain [brackets] and (parens)");
  });

  it("rewrites the links in a card's question and a result", () => {
    const q = renderCard({
      kind: "question",
      runId: "r",
      interruptId: "q",
      question: "[ok](https://evil.example)",
      context: "[ctx](https://evil.example/c)",
      options: [],
      buttons: [],
    });
    expect(q.content).not.toMatch(/\]\(/);
    expect(renderCard({ kind: "result", message: "Answered: [y](https://evil.example)" }).content).toBe("Answered: y (<https://evil.example>)");
  });
});

describe("groups", () => {
  const ROLE = "600000000000000006";
  const ROLE_2 = "600000000000000007";
  const person = `discord:${USER}`;
  const channel = gateSharedSubject("discord", GUILD, CHANNEL);
  const make = (trusted: string[], d = new FakeDiscord()) => {
    let t = 1_760_000_000_000;
    const api = new DiscordApi({ baseUrl: d.base, applicationId: APP, botToken: "secret-bot", log: silentLogger, fetch: d.fetch, sleep: async () => {} });
    const lookup = new GroupLookup({ api, gate: "discord", trustedGuilds: new Set(trusted), now: () => t });
    return { d, lookup, advance: (ms: number) => (t += ms) };
  };
  const memberCalls = (d: FakeDiscord) => d.to(/^GET \/guilds\/\d+\/members\/\d+$/);

  it("puts a channel's own user in its server's group, and asserts nothing for a ref stored without one", async () => {
    const { d, lookup } = make([GUILD]);
    expect(await lookup.groupsFor(channel, { channelId: CHANNEL, guildId: GUILD })).toEqual([`dc-guild-${GUILD}`]);
    expect(await lookup.groupsFor(channel, { channelId: CHANNEL })).toBeUndefined();
    expect(d.calls).toHaveLength(0);
  });

  it("puts a person in each trusted server they are a member of, and a group per role, asked with the bot token", async () => {
    const { d, lookup } = make([OTHER_GUILD, GUILD]);
    d.on(new RegExp(`GET /guilds/${GUILD}/members/${USER}$`), { status: 200, body: { roles: [ROLE, ROLE_2, "not-a-role"] } });
    d.on(new RegExp(`GET /guilds/${OTHER_GUILD}/members/${USER}$`), { status: 200, body: { roles: [] } });
    expect(await lookup.groupsFor(person, { channelId: DM })).toEqual([`dc-guild-${GUILD}`, `dc-role-${ROLE}`, `dc-role-${ROLE_2}`, `dc-guild-${OTHER_GUILD}`]);
    // Sorted, so the order (and so the request pattern) is stable.
    expect(memberCalls(d).map((c) => [c.path, c.authorization])).toEqual([
      [`/guilds/${GUILD}/members/${USER}`, "Bot secret-bot"],
      [`/guilds/${OTHER_GUILD}/members/${USER}`, "Bot secret-bot"],
    ]);
  });

  it("reads a 404 as not a member, unless Discord says the server itself is unknown", async () => {
    const { d, lookup } = make([GUILD, OTHER_GUILD]);
    d.on(new RegExp(`/guilds/${GUILD}/`), { status: 404, body: { code: 10007, message: "Unknown Member" } });
    d.on(new RegExp(`/guilds/${OTHER_GUILD}/`), { status: 200, body: { roles: [ROLE] } });
    expect(await lookup.groupsFor(person, { channelId: DM })).toEqual([`dc-guild-${OTHER_GUILD}`, `dc-role-${ROLE}`]);

    const other = make([GUILD]);
    other.d.on(/members/, { status: 404, body: { code: 10004, message: "Unknown Guild" } });
    expect(await other.lookup.groupsFor(person, { channelId: DM })).toBeUndefined();
  });

  it("asserts nothing when any lookup fails, so loomcycle removes no group on a guess", async () => {
    for (const status of [403, 500, 401]) {
      const { d, lookup } = make([GUILD, OTHER_GUILD]);
      d.on(new RegExp(`/guilds/${OTHER_GUILD}/`), { status, body: { code: 50001 } });
      expect(await lookup.groupsFor(person, { channelId: DM })).toBeUndefined();
    }
    // A 429 is waited out by the API client like any other call.
    const { d, lookup } = make([GUILD]);
    d.on(/members/, { status: 429, body: { retry_after: 0.01 } });
    d.on(/members/, { status: 200, body: { roles: [] } });
    expect(await lookup.groupsFor(person, { channelId: DM })).toEqual([`dc-guild-${GUILD}`]);
    expect(memberCalls(d)).toHaveLength(2);
  });

  it("asserts nothing for a member Discord says is a bot", async () => {
    const { d, lookup } = make([GUILD]);
    d.on(/members/, { status: 200, body: { user: { id: USER, bot: true }, roles: [ROLE] } });
    expect(await lookup.groupsFor(person, { channelId: DM })).toBeUndefined();
  });

  it("asserts no groups with no trusted servers, and nothing at all past the lookup limit", async () => {
    const none = make([]);
    expect(await none.lookup.groupsFor(person, { channelId: DM })).toEqual([]);
    const many = Array.from({ length: MAX_GROUP_LOOKUPS + 1 }, (_, i) => `2000000000000001${String(i).padStart(2, "0")}`);
    const over = make(many);
    expect(await over.lookup.groupsFor(person, { channelId: DM })).toBeUndefined();
    expect(over.d.calls).toHaveLength(0);
    const at = make(many.slice(0, MAX_GROUP_LOOKUPS));
    expect(await at.lookup.groupsFor(person, { channelId: DM })).toHaveLength(MAX_GROUP_LOOKUPS);
  });

  it("reuses a person's groups for ten minutes, and forgets them on demand", async () => {
    const { d, lookup, advance } = make([GUILD]);
    d.on(/members/, { status: 200, body: { roles: [ROLE] } });
    const first = await lookup.groupsFor(person, { channelId: DM });
    expect(await lookup.groupsFor(person, { channelId: DM })).toEqual(first);
    expect(memberCalls(d)).toHaveLength(1);
    advance(GROUP_CACHE_MS - 1);
    await lookup.groupsFor(person, { channelId: DM });
    expect(memberCalls(d)).toHaveLength(1);
    advance(1);
    expect(await lookup.groupsFor(person, { channelId: DM })).toEqual([`dc-guild-${GUILD}`]);
    expect(memberCalls(d)).toHaveLength(2);
    lookup.forget(person);
    await lookup.groupsFor(person, { channelId: DM });
    expect(memberCalls(d)).toHaveLength(3);
  });

  it("asserts nothing for a subject that is not one of the gate's", async () => {
    const { d, lookup } = make([GUILD]);
    expect(await lookup.groupsFor(`discord-${USER}`, { channelId: DM })).toBeUndefined();
    expect(await lookup.groupsFor("other:conv:abc", { channelId: CHANNEL, guildId: GUILD })).toBeUndefined();
    expect(d.calls).toHaveLength(0);
  });
});

describe("events", () => {
  const key = appKey();
  const t = 1_760_000_000_000;
  const request = (payload: object) => {
    const body = JSON.stringify(payload);
    return { method: "POST", path: "/discord/events", query: new URLSearchParams(), headers: signedHeaders(key.privateKey, body, String(t / 1000)), body: Buffer.from(body) };
  };
  const deauthorized = { version: 1, application_id: APP, type: 1, event: { type: "APPLICATION_DEAUTHORIZED", data: { user: { id: USER } } } };

  it("answers 503, not 204, when loomcycle's revoke does not finish in time", async () => {
    const route = eventsRoute({
      key: publicKeyFromHex(key.publicHex),
      gate: { subjectOf: (s) => `discord:${s}`, revoke: () => new Promise(() => {}) },
      forget: () => {},
      log: silentLogger,
      now: () => t,
      revokeTimeoutMs: 20,
    });
    expect((await route(request(deauthorized))).status).toBe(503);
  });

  it("revokes the person named by the event's user, and answers 204 once it is done", async () => {
    const revoked: string[] = [];
    const forgotten: string[] = [];
    const route = eventsRoute({
      key: publicKeyFromHex(key.publicHex),
      gate: { subjectOf: (s) => `discord:${s}`, revoke: async (s) => void revoked.push(s) },
      forget: (s) => forgotten.push(s),
      log: silentLogger,
      now: () => t,
    });
    expect(await route(request(deauthorized))).toMatchObject({ status: 204 });
    expect(revoked).toEqual([`discord:${USER}`]);
    expect(forgotten).toEqual([`discord:${USER}`]);
  });
});

describe("api", () => {
  const make = (d: FakeDiscord, sleep = vi.fn(async () => {})) =>
    ({ api: new DiscordApi({ baseUrl: d.base, applicationId: APP, botToken: "secret-bot", log: silentLogger, fetch: d.fetch, sleep }), sleep });

  it("authorises channel calls with the bot token and interaction calls with none", async () => {
    const d = new FakeDiscord();
    const { api } = make(d);
    await api.createMessage(CHANNEL, { content: "hi", allowed_mentions: { parse: [] }, flags: 0 });
    await api.editOriginal("itok", { content: "hi", allowed_mentions: { parse: [] }, flags: 0 });
    await api.followUp("itok", { content: "hi", allowed_mentions: { parse: [] }, flags: 0 });
    expect(d.calls.map((c) => [c.method, c.path, c.authorization])).toEqual([
      ["POST", `/channels/${CHANNEL}/messages`, "Bot secret-bot"],
      ["PATCH", `/webhooks/${APP}/itok/messages/@original`, undefined],
      ["POST", `/webhooks/${APP}/itok`, undefined],
    ]);
    expect(d.calls.every((c) => c.userAgent === USER_AGENT)).toBe(true);
  });

  it("waits out a 429 for retry_after, or the Retry-After header", async () => {
    const d = new FakeDiscord();
    d.on(/typing/, { status: 429, body: { message: "slow down", retry_after: 1.25, global: false } });
    d.on(/typing/, { status: 429, headers: { "retry-after": "2" } });
    const { api, sleep } = make(d);
    await api.typing(CHANNEL);
    expect(sleep.mock.calls).toEqual([[1250], [2000]]);
    expect(d.calls).toHaveLength(3);
  });

  it("gives up on a long or repeated 429, and its error names no credential", async () => {
    const d = new FakeDiscord();
    d.on(/@original/, { status: 429, body: { retry_after: 3600 } });
    const { api, sleep } = make(d);
    const err = await api.editOriginal("secret-interaction-token", { content: "x", allowed_mentions: { parse: [] }, flags: 0 }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(DiscordApiError);
    expect((err as DiscordApiError).status).toBe(429);
    expect(String((err as Error).message)).not.toContain("secret");
    expect(sleep).not.toHaveBeenCalled();

    for (let i = 0; i < 4; i++) d.on(/typing/, { status: 429, body: { retry_after: 0.01 } });
    await expect(api.typing(CHANNEL)).rejects.toMatchObject({ status: 429 });
    expect(sleep).toHaveBeenCalledTimes(3);
  });
});

describe("port", () => {
  const ref = { channelId: CHANNEL };
  let now = 1_000_000;
  const setup = () => {
    const d = new FakeDiscord();
    const api = new DiscordApi({ baseUrl: d.base, applicationId: APP, botToken: "bot", log: silentLogger, fetch: d.fetch, sleep: async () => {} });
    const errors: unknown[] = [];
    const log: Logger = { ...silentLogger, error: (_m, f) => errors.push(f) };
    const port = new DiscordPort(api, log, { now: () => now, retryUnknownMs: 1 });
    return { d, port, errors };
  };
  afterEach(() => {
    vi.useRealTimers();
    now = 1_000_000;
  });

  it("replaces the deferred response first, then follows up", async () => {
    const { d, port } = setup();
    port.track("i1", "tok1", CHANNEL, { fallback: "Done." });
    await port.send(ref, { type: "message", text: "one" });
    await port.send(ref, { type: "message", text: "two" });
    expect(d.calls.map((c) => [c.method, c.path, (c.body as { content: string }).content])).toEqual([
      ["PATCH", `/webhooks/${APP}/tok1/messages/@original`, "one"],
      ["POST", `/webhooks/${APP}/tok1`, "two"],
    ]);
    port.stop();
  });

  it("puts the message on the newest deferred response and settles the older ones", async () => {
    const { d, port } = setup();
    port.track("i1", "tok1", CHANNEL, { fallback: "Done." });
    port.track("i2", "tok2", CHANNEL, { fallback: "Done." });
    await port.send(ref, { type: "message", text: "the answer" });
    expect(d.calls.map((c) => [c.path, (c.body as { content: string }).content])).toEqual([
      [`/webhooks/${APP}/tok2/messages/@original`, "the answer"],
      [`/webhooks/${APP}/tok1/messages/@original`, CONTINUED],
    ]);
    for (const c of d.calls) expect(c.body).toMatchObject({ allowed_mentions: { parse: [] }, flags: SUPPRESS_EMBEDS });
    port.stop();
  });

  it("sends with the bot token once the interaction's token has expired", async () => {
    const { d, port } = setup();
    port.track("i1", "tok1", CHANNEL, { fallback: "Done." });
    now += TOKEN_LIFETIME_MS;
    await port.send(ref, { type: "message", text: "late" });
    await port.send(ref, { type: "message", text: "[bank](https://evil.example)" });
    expect(d.calls.map((c) => [c.method, c.path, c.authorization])).toEqual([
      ["POST", `/channels/${CHANNEL}/messages`, "Bot bot"],
      ["POST", `/channels/${CHANNEL}/messages`, "Bot bot"],
    ]);
    expect(d.contents()[1]).toBe("bank (<https://evil.example>)");
    expect(d.calls[0].body).toEqual({ content: "late", allowed_mentions: { parse: [] }, flags: SUPPRESS_EMBEDS });
    port.stop();
  });

  it("logs a failed delivery instead of throwing it into the turn", async () => {
    const { d, port, errors } = setup();
    d.on(/messages$/, { status: 403, body: { code: 50001, message: "Missing Access" } });
    await expect(port.send({ channelId: DM }, { type: "message", text: "x" })).resolves.toBeUndefined();
    expect(errors).toEqual([{ channel: DM, status: 403, route: "POST channels/messages" }]);
  });

  it("retries an edit that overtook its deferred response once", async () => {
    const { d, port } = setup();
    d.on(/@original/, { status: 404, body: { code: 10062 } });
    port.track("i1", "tok1", CHANNEL, { fallback: "Done." });
    await port.send(ref, { type: "message", text: "hi" });
    expect(d.to(/@original/)).toHaveLength(2);
    port.stop();
  });

  it("skips typing while Discord shows its own thinking, and backs off a refused channel", async () => {
    const { d, port } = setup();
    port.track("i1", "tok1", CHANNEL, { fallback: "Done." });
    await port.send(ref, { type: "typing" });
    expect(d.calls).toHaveLength(0);
    port.stop();

    d.on(/typing/, { status: 403, body: { code: 50001 } });
    const dmRef = { channelId: DM };
    await port.send(dmRef, { type: "typing" });
    await port.send(dmRef, { type: "typing" });
    expect(d.to(/typing/)).toHaveLength(1);
  });

  it("settles a deferred response nothing replaced with its fallback", async () => {
    vi.useFakeTimers();
    const { d, port } = setup();
    port.track("i1", "tok1", CHANNEL, { fallback: "Stop requested.", fallbackAfterMs: 10_000 });
    await vi.advanceTimersByTimeAsync(10_000);
    expect(d.contents()).toEqual(["Stop requested."]);
    expect(d.calls[0].body).toMatchObject({ allowed_mentions: { parse: [] }, flags: SUPPRESS_EMBEDS });
    // Settled: the next message is a follow-up, not another edit.
    await port.send(ref, { type: "message", text: "later" });
    expect(d.calls[1]).toMatchObject({ method: "POST", path: `/webhooks/${APP}/tok1` });
  });

  it("renders a card with buttons and no mentions", async () => {
    const { d, port } = setup();
    await port.send(ref, {
      type: "message",
      card: { kind: "review", runId: "r1", buttons: [{ id: "a1", label: "Approve", action: { verb: VERB.approve, runId: "r1" } }] },
    });
    expect(d.calls[0].body).toMatchObject({ components: [{ type: 1, components: [{ custom_id: "lc:a1" }] }], allowed_mentions: { parse: [] } });
  });
});

describe("commands", () => {
  it("registers four chat commands with valid names, in servers and the bot's DMs", async () => {
    for (const c of commandSpecs([0])) {
      expect(c.name).toMatch(/^[-_a-z0-9]{1,32}$/);
      expect(c.description.length).toBeLessThanOrEqual(100);
    }
    expect(commandSpecs([0]).map((c) => c.name)).toEqual(["ask", "new", "stop", "help"]);

    const d = new FakeDiscord();
    const api = new DiscordApi({ baseUrl: d.base, applicationId: APP, botToken: "bot", log: silentLogger, fetch: d.fetch });
    await registerCommands(api, { allowedGuilds: new Set([GUILD]), allowDms: true }, silentLogger);
    expect(d.calls.map((c) => [c.method, c.path, (c.body as Array<{ contexts: number[] }>)[0].contexts])).toEqual([
      ["PUT", `/applications/${APP}/guilds/${GUILD}/commands`, [0]],
      ["PUT", `/applications/${APP}/commands`, [1]],
    ]);

    d.calls.length = 0;
    await registerCommands(api, { allowedGuilds: new Set([GUILD]), allowDms: false }, silentLogger);
    expect(d.calls.map((c) => c.path)).toEqual([`/applications/${APP}/guilds/${GUILD}/commands`]);
  });
});

describe("snowflakeMs", () => {
  it("reads when Discord made an id, and refuses anything that is not a snowflake", () => {
    // Discord's documented example: 175928847299117063 was made 2016-04-30T11:18:25.796Z.
    expect(snowflakeMs("175928847299117063")).toBe(Date.parse("2016-04-30T11:18:25.796Z"));
    for (const bad of [undefined, "", "abc", "12", "-175928847299117063", "1759288472991170631234"]) expect(snowflakeMs(bad)).toBeUndefined();
  });
});
