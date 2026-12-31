// One platform conversation driving one loomcycle interactive run (RFC EN
// §5-6, generalised by RFC EQ).
//
// Messages are handled one at a time per conversation. The run's event stream
// is consumed in the background and rendered turn by turn. The stream is never
// re-attached: loomcycle's run stream has no resume position, so a re-attach
// would replay the whole conversation into the chat. Instead, when the bridge
// has no live stream for a conversation (a restart, a dropped connection, an
// idle cancel), the next message continues the stored loomcycle SESSION in a
// fresh run, which gives the agent its full history and sends nothing twice.

import { randomBytes } from "node:crypto";

import type { AgentEvent, PromptContent, PromptSegment } from "@loomcycle/client";

import {
  isButtonInput,
  MAX_OPTION_BUTTONS,
  MAX_OPTIONS,
  numberedOptions,
  optionLabels,
  pickOption,
  recommendedEmphasis,
  VERB,
  type CanonicalCard,
  type CardAction,
  type CardButton,
  type CardInput,
} from "./cards.js";
import type { Health } from "./health.js";
import { legacySubject, type RunAs, type Speaker } from "./identity.js";
import type { PlatformCapabilities, PlatformInfo } from "./platform.js";
import type { BridgePort, ClientFactory, Logger, RunClient } from "./ports.js";
import { MessageSink, StreamSink, type MessageSinkOptions, type StreamSinkOptions, type TurnSink } from "./renderer.js";
import type { ConversationRecord, ConversationStore, StoredQuestion } from "./store.js";
import { HELP_TEXT, parseCommand, VOICE_HELP_TEXT, type Command } from "./text.js";
import { statusOf, type TokenSource } from "./tokens.js";
import {
  announceLine,
  ATTACHED_FILES_HEADER,
  declaredType,
  extensionOf,
  FILE_TEXT,
  FILE_TYPES,
  fileBlock,
  fileLine,
  hasFiles,
  logType,
  missingLine,
  putResultOf,
  refusalText,
  sniff,
  type BlockInputClient,
  type FileClient,
  type FileIn,
  type FilePort,
  type FileRefusal,
  type FilesConfig,
  type InboxPutResult,
  type InputBlock,
} from "./files.js";
import {
  echoLine,
  pickFormat,
  spokenPart,
  VOICE_PREFIX,
  VOICE_TEXT,
  VoiceRefusedError,
  type VoiceClient,
  type VoiceConfig,
  type VoiceIn,
  type VoiceInfoCache,
  type VoicePort,
} from "./voice.js";

export interface ConversationDeps<TRef> {
  platform: PlatformInfo;
  capabilities: PlatformCapabilities;
  agent: string;
  store: ConversationStore<TRef>;
  broker: TokenSource;
  clients: ClientFactory;
  port: BridgePort<TRef>;
  log: Logger;
  health?: Health;
  now?: () => number;
  stream?: StreamSinkOptions;
  message?: MessageSinkOptions;
  /** Set when the bridge takes voice messages (RFC GA). */
  voice?: { port: VoicePort<TRef>; config: VoiceConfig; info: VoiceInfoCache };
  /** Set when the bridge takes attached files (RFC HE). */
  files?: { port: FilePort; config: FilesConfig };
}

/** How long a recording's download may take. */
const VOICE_DOWNLOAD_MS = 60_000;

/** How long one attached file's download may take. */
const FILE_DOWNLOAD_MS = 60_000;

/** A file that passed its checks, held in memory until it is put. */
interface CheckedFile {
  name: string;
  type: string;
  mime: string;
  bytes: Uint8Array;
}

/** What came in with the message that began the current turn. */
interface TurnInput {
  voice: boolean;
}

/** What a card action is answered with: a replacement card, or a short
 *  message that leaves the card as it was. */
export type CardResult = { card: CanonicalCard } | { message: string };

/** The untrusted-block label for what a chat participant wrote. */
export const UNTRUSTED_KIND = "user_input";

/** What an untrusted owner hears when a question or review needs typed text. */
export const UNTRUSTED_TYPED_ANSWER_TEXT =
  "This needs a typed answer, which can't be accepted in this chat. Choose an option on the card, or decline it.";

/** At most this many untrusted messages wait for a turn to finish. */
export const MAX_DEFERRED = 20;

const DEFERRED_FULL_TEXT = "The agent is still answering. Please wait for it to finish, then send your message again.";

/** Who may act in a conversation a guest opened, until a member claims it. */
const NO_OWNER = "a member, not a guest,";

interface Live {
  abort: AbortController;
  runId?: string;
  agentId?: string;
  /** The run has finished its turn and waits for the next message. */
  parked: boolean;
  started: Promise<void>;
  markStarted: () => void;
}

interface PendingQuestion {
  runId: string;
  interruptId: string;
  options: string[];
  /** The question takes an answer outside its options (RFC HG). */
  allowOther: boolean;
}

/** The longest answer of a person's own loomcycle takes (RFC HG §3.2). */
export const MAX_OTHER_ANSWER_CHARS = 4000;

/** What an owner hears when a typed reply is none of the options. */
export function numberPromptText(n: number): string {
  return `Please reply with a number from 1 to ${n}.`;
}

export const OTHER_ANSWER_TOO_LONG_TEXT = `That answer is too long. Please keep it under ${MAX_OTHER_ANSWER_CHARS} characters.`;

/** allowsOther reads an Interruption's allow_other. A loomcycle older than
 *  RFC HG P1 sends none, and the installed @loomcycle/client types none, so
 *  it is read off the event as an unknown and only true counts. */
function allowsOther(intr: object): boolean {
  return (intr as { allow_other?: unknown }).allow_other === true;
}

/** friendlyError turns a failed run start into something a chat user can act on. */
export function friendlyError(status: number | undefined): string {
  switch (status) {
    case 429:
      return "You're sending messages faster than the agent accepts them. Please wait a minute and try again.";
    case 403:
      return "The agent isn't available to you. Ask your administrator to check the bot's configuration.";
    case 401:
      return "I couldn't sign you in to the agent. Please try again.";
    case 409:
      return "The agent is still busy with an earlier request. Please send your message again in a moment.";
    default:
      return "I couldn't reach the agent. Please try again in a moment.";
  }
}

/** LOST_RUN_TEXT is said when a run's stream breaks with no answer from
 *  loomcycle (it restarted, or the connection dropped). The run may still be
 *  alive; the next message ends it and continues the conversation. */
export const LOST_RUN_TEXT =
  "The connection to the agent was interrupted (it may have been restarted). Send your message again and the conversation continues.";

/** SESSION_BUSY_RETRY_MS: how long to wait before each new try when loomcycle
 *  says the session is still held by another run. A run this bridge just
 *  cancelled can hold it for a moment before it lets go. */
export const SESSION_BUSY_RETRY_MS = [500, 1000, 2000];

/** isSessionBusy reports loomcycle's 409 session_busy, not any other 409. */
export function isSessionBusy(err: unknown): boolean {
  const e = err as { name?: unknown; code?: unknown } | null;
  return statusOf(err) === 409 && (e?.name === "SessionBusyError" || e?.code === "session_busy");
}

export function resultCard(message: string): CanonicalCard {
  return { kind: "result", message };
}

/** discardsAttempt: a model call broke after it had streamed part of its
 *  answer, and the turn is asked for again. Read off the event as an unknown:
 *  the installed @loomcycle/client types no such field. */
function discardsAttempt(ev: AgentEvent): boolean {
  const { retry, fallback } = ev as {
    retry?: { discards_attempt?: unknown };
    fallback?: { discards_attempt?: unknown };
  };
  return retry?.discards_attempt === true || fallback?.discards_attempt === true;
}

export class Conversation<TRef> {
  private live?: Live;
  private sink?: TurnSink;
  private pending?: PendingQuestion;
  /** The actions behind the buttons of the open card, by button id. A
   *  question's are saved with it in the record (rec.question), so its card
   *  still works after a restart (RFC HG §4.3); a review's are not. */
  private buttons = new Map<string, CardAction>();
  /** Untrusted messages that arrived mid-turn, delivered when the turn ends. */
  private deferred: string[] = [];
  private limitShown = false;
  /** How the turn in progress began, and the text it has written so far:
   *  what a spoken reply is made of. */
  private turnInput: TurnInput = { voice: false };
  private turnText = "";
  /** The length of turnText before the model call in progress. */
  private turnSettled = 0;
  private queue: Promise<unknown> = Promise.resolve();
  private readonly now: () => number;

  constructor(
    private rec: ConversationRecord<TRef>,
    private readonly deps: ConversationDeps<TRef>,
  ) {
    this.now = deps.now ?? Date.now;
  }

  get record(): Readonly<ConversationRecord<TRef>> {
    return this.rec;
  }

  /** True while a run's stream is being consumed. */
  get hasLiveRun(): boolean {
    return this.live !== undefined;
  }

  /** The most recent inbound reference, so replies follow a moved address. */
  updateRef(ref: TRef): void {
    this.rec.ref = ref;
  }

  /** adoptGateSubjects carries a record a bridge stored while it ran with a
   *  loomcycle token over to the subjects it has as a gate. Its run subject
   *  and owner are "<platform>-<id>", and a gate gets tokens only for its own
   *  "<gate>:<id>" subjects: left as they were, the conversation could not
   *  run and its owner could not /new or answer its cards. Each is replaced
   *  only by the gate subject of the same identity, the one loomcycle links
   *  to that user by legacy_subject_prefix, so the session and memory carry
   *  on and no one becomes another's owner. Saved in turn with the messages. */
  adoptGateSubjects(runAs: RunAs, speaker: Speaker): void {
    const platform = this.deps.platform.name;
    let changed = false;
    if (this.rec.runSubject !== runAs.subject && this.rec.runSubject === legacySubject(platform, runAs.subject)) {
      this.rec.runSubject = runAs.subject;
      changed = true;
    }
    if (this.rec.ownerSubject && this.rec.ownerSubject !== speaker.subject && this.rec.ownerSubject === legacySubject(platform, speaker.subject)) {
      this.rec.ownerSubject = speaker.subject;
      changed = true;
    }
    if (changed) this.serial(() => this.save()).catch(() => undefined);
  }

  onMessage(speaker: Speaker, text: string): Promise<void> {
    return this.serial(() => this.handleMessage(speaker, text));
  }

  /** onVoice takes a voice message (RFC GA). */
  onVoice(speaker: Speaker, voice: VoiceIn): Promise<void> {
    return this.serial(() => this.handleVoice(speaker, voice));
  }

  /** onFile takes the files one message carries, with what was typed beside
   *  them (RFC HE). */
  onFile(speaker: Speaker, files: readonly FileIn[], text: string): Promise<void> {
    return this.serial(() => this.handleFiles(speaker, files, text));
  }

  onCardAction(speaker: Speaker, input: CardInput): Promise<CardResult> {
    return this.serial(() => this.handleCardAction(speaker, input));
  }

  /** endIfIdle cancels the run when nobody has written for idleMs. The session
   *  is kept, so the next message continues the conversation. */
  endIfIdle(idleMs: number): Promise<void> {
    return this.serial(async () => {
      if (!this.live || this.now() - this.rec.lastActivityAt < idleMs) return;
      this.deps.log.info("conversation idle, ending run", { conversation: this.rec.conversationId, run: this.live.runId });
      await this.endRun("idle");
    });
  }

  /** stop ends the run without starting another (bridge shutdown). */
  stop(): Promise<void> {
    return this.serial(async () => {
      // On shutdown only drop our stream: the run stays parked in loomcycle
      // and the next process continues the session.
      this.live?.abort.abort();
      this.live = undefined;
    });
  }

  private serial<T>(fn: () => Promise<T>): Promise<T> {
    const p = this.queue.then(fn, fn);
    this.queue = p.catch(() => undefined);
    return p;
  }

  private reason(what: string): string {
    return `${this.deps.platform.name}-bridge: ${what}`;
  }

  /** runClient is loomcycle as the conversation's run identity: the person in
   *  a 1:1 chat, the conversation itself in a shared one. */
  private async runClient(): Promise<RunClient & Partial<VoiceClient> & Partial<FileClient>> {
    const token = await this.deps.broker.tokenFor(this.rec.runSubject, this.rec.runName, this.rec.ref);
    this.deps.health?.loomcycle();
    return this.deps.clients(token);
  }

  /** claimOwner gives a conversation a guest opened to the first member who
   *  acts in it. A guest never claims one. */
  private async claimOwner(speaker: Speaker): Promise<void> {
    if (this.rec.ownerSubject || speaker.guest) return;
    this.rec.ownerSubject = speaker.subject;
    this.rec.ownerName = speaker.name;
    await this.save();
  }

  private ownerLabel(): string {
    return this.rec.ownerSubject ? this.rec.ownerName : NO_OWNER;
  }

  private async save(): Promise<void> {
    await this.deps.store.put(this.rec);
  }

  private async say(text: string): Promise<void> {
    await this.deps.port.send(this.rec.ref, { type: "message", text });
  }

  private async handleMessage(speaker: Speaker, raw: string): Promise<void> {
    const text = raw.trim();
    if (!text) return;
    this.rec.lastActivityAt = this.now();
    await this.claimOwner(speaker);
    const isOwner = speaker.subject === this.rec.ownerSubject;

    const command = parseCommand(text);
    // In a shared chat the run is the owner's: another member may talk to
    // the agent, but not stop it, throw the conversation away or change how
    // it answers.
    if ((command === "new" || command === "stop" || isVoiceSetting(command)) && !isOwner) {
      await this.say(`Only ${this.rec.ownerSubject ? `${this.rec.ownerName}, who started this conversation,` : NO_OWNER} can do that.`);
      return;
    }
    switch (command) {
      case "help": {
        const help = this.deps.platform.helpText || HELP_TEXT;
        await this.say(this.deps.voice ? `${help}\n${VOICE_HELP_TEXT}` : help);
        return;
      }
      case "voice":
      case "voice on":
      case "voice off":
      case "voice auto":
        await this.voiceCommand(command);
        return;
      case "stop":
        if (!this.live?.runId || !(await this.cancelTurn("stopped by /stop"))) await this.say("Nothing is running.");
        return;
      case "new":
        await this.endRun("new conversation");
        this.rec.sessionId = undefined;
        this.rec.ownerSubject = speaker.subject;
        this.rec.ownerName = speaker.name;
        await this.save();
        await this.say("Starting fresh: your next message begins a new conversation.");
        return;
    }

    await this.deliver(speaker, text, undefined);
  }

  /** deliver hands a message's text to the agent: as the answer to an open
   *  question, into the live run, or as a new run. voice is set when the text
   *  is a voice message's transcript. */
  private async deliver(speaker: Speaker, text: string, voice: TurnInput | undefined): Promise<void> {
    await this.restoreQuestion();
    const isOwner = speaker.subject === this.rec.ownerSubject;
    // A plain reply from the owner answers the open question.
    if (this.pending && isOwner && this.pending.runId === this.live?.runId) {
      const p = this.pending;
      // A pick by number or by an option's text is an answer the agent
      // offered, as a drawn button is, so an untrusted speaker may make it.
      let answer = p.options.length > 0 ? pickOption(text, p.options) : undefined;
      if (answer === undefined) {
        if (p.options.length > 0 && !p.allowOther) {
          await this.say(numberPromptText(p.options.length));
          return;
        }
        // An answer of their own reaches the agent as the question's
        // result, not as an untrusted block, so an untrusted speaker cannot
        // type one.
        if (speaker.trust === "untrusted") {
          await this.say(UNTRUSTED_TYPED_ANSWER_TEXT);
          return;
        }
        // loomcycle caps an "other" answer; a free-text question has no cap.
        if (p.options.length > 0 && text.length > MAX_OTHER_ANSWER_CHARS) {
          await this.say(OTHER_ANSWER_TOO_LONG_TEXT);
          return;
        }
        answer = text;
      }
      this.clearQuestion();
      await this.resolve(p, answer, speaker.subject);
      await this.save();
      return;
    }

    // The agent is told a message was spoken by a fixed line the bridge adds
    // here, never by anything in the audio (RFC GA D9).
    const body = voice ? `${VOICE_PREFIX}\n${text}` : text;
    // A shared chat runs as itself, so the agent needs every speaker named.
    const forAgent = this.rec.scope !== "personal" ? `[${speaker.name}] ${body}` : body;
    // The last message in decides how the turn is answered.
    this.turnInput = voice ?? { voice: false };

    if (speaker.trust === "untrusted") {
      await this.deliverUntrusted(forAgent);
      return;
    }

    if (this.live?.runId) {
      try {
        const client = await this.runClient();
        await client.sendRunInput(this.live.runId, forAgent);
        if (this.live.parked) this.clearTurnText();
        this.live.parked = false;
        await this.save();
        return;
      } catch (err) {
        const s = statusOf(err);
        if (s !== 404 && s !== 409) throw err;
        // The run ended between its last event and this message.
        this.dropLive();
      }
    }
    await this.startRun({ type: "trusted-text", text: forAgent });
  }

  /** deliverUntrusted gives the agent an untrusted speaker's text as an
   *  untrusted block. A live run's input takes only trusted text, so the text
   *  is never sent into one: a parked run is ended and its session continued
   *  with the block; a run mid-turn gets it once the turn ends. */
  private async deliverUntrusted(text: string): Promise<void> {
    const live = this.live;
    if (live?.runId && !live.parked) {
      if (this.deferredFull()) {
        await this.say(DEFERRED_FULL_TEXT);
        return;
      }
      this.deferred.push(text);
      await this.save();
      return;
    }
    await this.restartWith(text);
  }

  /** deferredFull says an untrusted message would be refused now: a run is
   *  mid-turn and the messages waiting for it are at their cap. */
  private deferredFull(): boolean {
    return !!this.live?.runId && !this.live.parked && this.deferred.length >= MAX_DEFERRED;
  }

  /** restartWith ends the parked run, if any, and continues the session in a
   *  new run whose prompt is text as an untrusted block. */
  private async restartWith(text: string): Promise<void> {
    if (this.live) {
      const agentId = this.live.agentId;
      this.dropLive();
      await this.finishTurn().catch(() => undefined);
      // startRun ends the run named here before it continues the session.
      this.rec.agentId = agentId;
    }
    await this.startRun({ type: "untrusted-block", kind: UNTRUSTED_KIND, text });
  }

  /** flushDeferred delivers the untrusted messages that waited for a turn. */
  private flushDeferred(): Promise<void> {
    return this.serial(async () => {
      if (this.deferred.length === 0) return;
      if (this.live?.runId && !this.live.parked) return;
      const text = this.deferred.splice(0).join("\n\n");
      await this.restartWith(text);
    });
  }

  private async startRun(block: PromptContent): Promise<void> {
    const client = await this.runClient();
    // A run left by an earlier process, or ended above, is not ours to drive:
    // end it, so two runs never write into one session.
    if (this.rec.agentId) {
      await client.cancelAgent(this.rec.agentId, { reason: this.reason("continued in a new run") }).catch(() => undefined);
      this.rec.agentId = undefined;
      this.rec.runId = undefined;
    }
    const segments: PromptSegment[] = [{ role: "user", content: [block] }];
    const abort = new AbortController();
    let markStarted!: () => void;
    const started = new Promise<void>((r) => (markStarted = r));
    const live: Live = { abort, parked: false, started, markStarted };
    this.live = live;
    this.limitShown = false;
    this.clearTurnText();
    const open = () =>
      this.rec.sessionId
        ? client.continueSession({ sessionId: this.rec.sessionId, segments, interactive: true, signal: abort.signal })
        : client.runStreaming({ agent: this.deps.agent, segments, interactive: true, signal: abort.signal });
    void this.pump(this.openWhenFree(open, abort.signal), live);
    // Later messages must see the run id, so wait for the run to announce it.
    await started;
  }

  /** openWhenFree starts the run, starting it again while loomcycle answers
   *  session_busy: after loomcycle restarts and resumes a parked run, or just
   *  after this bridge cancelled one, the session is held for a moment. Any
   *  other error, or the last busy answer, reaches pump as before. */
  private async *openWhenFree(open: () => AsyncIterable<AgentEvent>, signal: AbortSignal): AsyncIterable<AgentEvent> {
    for (let attempt = 0; ; attempt++) {
      const it = open()[Symbol.asyncIterator]();
      let first: IteratorResult<AgentEvent>;
      try {
        first = await it.next();
      } catch (err) {
        const wait = SESSION_BUSY_RETRY_MS[attempt];
        if (!isSessionBusy(err) || wait === undefined || signal.aborted) throw err;
        this.deps.log.info("session busy, starting the run again", { conversation: this.rec.conversationId, attempt: attempt + 1 });
        await new Promise((r) => setTimeout(r, wait));
        if (signal.aborted) throw err;
        continue;
      }
      if (first.done) return;
      yield first.value;
      for (;;) {
        const next = await it.next();
        if (next.done) return;
        yield next.value;
      }
    }
  }

  private async pump(events: AsyncIterable<AgentEvent>, live: Live): Promise<void> {
    // lost: the stream broke with no answer from loomcycle (no HTTP status):
    // it restarted, or the connection dropped. The run may still be alive and
    // still hold the session, so its ids are kept: the next message's
    // startRun cancels it and continues the session, instead of being
    // refused with session_busy until the run ends on its own.
    let lost = false;
    try {
      for await (const ev of events) {
        if (this.live !== live) break;
        this.deps.health?.loomcycle();
        await this.onEvent(ev, live);
      }
    } catch (err) {
      if (!live.abort.signal.aborted && this.live === live) {
        this.clearTurnText();
        this.deps.log.error("run stream failed", {
          conversation: this.rec.conversationId,
          run: live.runId,
          status: statusOf(err),
          error: (err as Error)?.name,
        });
        if (statusOf(err) === 401) this.deps.broker.forget(this.rec.runSubject);
        lost = statusOf(err) === undefined && !!live.runId;
        await this.finishTurn(lost ? LOST_RUN_TEXT : friendlyError(statusOf(err)), true).catch(() => undefined);
      }
    } finally {
      live.markStarted();
      if (this.live === live) {
        this.live = undefined;
        // A lost run may still wait on its question: the saved one stays, and
        // the next message checks it against the run as after a restart.
        const saved = this.rec.question;
        this.clearQuestion();
        await this.finishTurn().catch(() => undefined);
        // A run that ended rather than parked: its last turn is spoken too.
        if (!live.abort.signal.aborted) this.speakTurn();
        if (lost) {
          this.rec.runId = live.runId;
          this.rec.agentId = live.agentId;
          this.rec.question = saved;
        } else {
          this.rec.runId = undefined;
          this.rec.agentId = undefined;
        }
        await this.save().catch(() => undefined);
        if (this.deferred.length > 0) void this.flushDeferred().catch(() => undefined);
      }
    }
  }

  private clearTurnText(): void {
    this.turnText = "";
    this.turnSettled = 0;
  }

  private canStream(): boolean {
    const mode = this.deps.capabilities.streaming;
    if (!this.deps.port.createStream || mode === "never") return false;
    return mode === "always" || this.rec.scope === "personal";
  }

  private turn(): TurnSink {
    if (!this.sink) {
      const { port } = this.deps;
      const open = port.createStream?.bind(port);
      this.sink =
        open && this.canStream()
          ? new StreamSink(open, port, this.rec.ref, {
              ...this.deps.stream,
              now: this.deps.stream?.now ?? this.now,
              onStop: () => void this.cancelTurn(`stopped in ${this.deps.platform.label}`),
            })
          : new MessageSink(port, this.rec.ref, { maxMessageChars: this.deps.capabilities.maxMessageChars, ...this.deps.message });
    }
    return this.sink;
  }

  /** finishTurn ends the open turn. note is shown in it; with always, a note is
   *  sent even when no turn is open. */
  private async finishTurn(note?: string, always = false): Promise<void> {
    const s = this.sink;
    this.sink = undefined;
    if (s) await s.finish(note);
    else if (note && always) await this.say(note);
  }

  /** drawButtons replaces the open card's buttons. */
  private drawButtons(actions: Array<Omit<CardButton, "id">>): CardButton[] {
    this.buttons.clear();
    return actions.map(({ label, action, emphasis }) => {
      const id = randomBytes(6).toString("base64url");
      this.buttons.set(id, action);
      return { id, label, action, ...(emphasis ? { emphasis } : {}) };
    });
  }

  private async onEvent(ev: AgentEvent, live: Live): Promise<void> {
    switch (ev.type) {
      case "session":
        if (ev.session_id) {
          this.rec.sessionId = ev.session_id;
          await this.save();
        }
        return;
      case "agent":
        // Only the run's own frame: a sub-agent's has a parent.
        if (ev.parent_agent_id || !ev.run_id) return;
        live.runId = ev.run_id;
        live.agentId = ev.agent_id;
        this.rec.runId = ev.run_id;
        this.rec.agentId = ev.agent_id;
        if (ev.session_id) this.rec.sessionId = ev.session_id;
        await this.save();
        live.markStarted();
        return;
      case "text":
        if (ev.text) {
          this.turnText += ev.text;
          await this.turn().text(ev.text);
        }
        return;
      case "tool_call":
        this.turn().tool(ev.tool_use?.name ?? "a tool");
        return;
      case "usage":
      case "tool_result":
        this.turnSettled = this.turnText.length;
        this.sink?.settle();
        return;
      case "retry":
      case "provider_fallback":
        if (discardsAttempt(ev)) {
          this.turnText = this.turnText.slice(0, this.turnSettled);
          await this.sink?.startOver();
        }
        return;
      case "limit":
        if (!this.limitShown && ev.limit) {
          this.limitShown = true;
          await this.turn().notice(ev.limit.message || "This conversation is close to its token budget.");
        }
        return;
      case "interruption_pending": {
        const intr = ev.interruption;
        if (!intr || !live.runId) return;
        await this.finishTurn();
        const options = optionLabels(intr.options);
        const allowOther = options.length > 0 && allowsOther(intr);
        // Read off the event as an unknown, as allow_other is: the installed
        // @loomcycle/client types none.
        const recommended = (intr as { recommended?: unknown }).recommended;
        const runId = live.runId;
        const interruptId = intr.interrupt_id;
        this.pending = { runId, interruptId, options, allowOther };
        const base = { runId, interruptId };
        // Buttons for the first options only; every option is numbered in
        // the card's text and answered by its number (RFC HG D4).
        const buttons = this.drawButtons([
          ...(options.length > 0
            ? options.slice(0, MAX_OPTION_BUTTONS).map((o) => ({
                label: o,
                action: { verb: VERB.answer, ...base, answer: o },
                emphasis: recommendedEmphasis(recommended, o),
              }))
            : [{ label: "Send", action: { verb: VERB.answer, ...base } }]),
          { label: "Decline", action: { verb: VERB.decline, ...base } },
        ]);
        const card: CanonicalCard = {
          kind: "question",
          runId,
          interruptId,
          question: intr.question ?? "",
          context:
            [
              intr.context,
              numberedOptions(options, allowOther, recommended),
              this.rec.scope === "personal" ? "" : `Only ${this.ownerLabel()} can answer.`,
            ]
              .filter(Boolean)
              .join("\n\n") || undefined,
          options,
          buttons,
        };
        // Saved before the card goes out: a card a restart could not answer
        // is the failure this record exists for.
        this.rec.question = { ...this.pending, options: [...options], buttons: Object.fromEntries(this.buttons) };
        await this.save();
        await this.deps.port.send(this.rec.ref, { type: "message", card });
        return;
      }
      case "awaiting_review": {
        if (!live.runId) return;
        await this.finishTurn();
        const base = { runId: live.runId };
        const buttons = this.drawButtons([
          { label: "Approve", action: { verb: VERB.approve, ...base } },
          { label: "Send back", action: { verb: VERB.reject, ...base } },
        ]);
        await this.deps.port.send(this.rec.ref, {
          type: "message",
          card: { kind: "review", runId: live.runId, round: ev.awaiting_review?.round, buttons },
        });
        return;
      }
      case "awaiting_input":
        live.parked = true;
        await this.finishTurn();
        this.speakTurn();
        if (this.deferred.length > 0) void this.flushDeferred().catch(() => undefined);
        return;
      case "turn_cancelled":
        this.clearTurnText();
        await this.finishTurn("_Stopped._");
        return;
      case "error":
        this.clearTurnText();
        this.deps.log.warn("run reported an error", { conversation: this.rec.conversationId, run: live.runId });
        await this.finishTurn(`The agent stopped with an error${live.runId ? ` (run ${live.runId})` : ""}.`, true);
        return;
      default:
        return;
    }
  }

  /** actionOf turns a card input into the action behind it. A button id the
   *  open card did not draw is no action at all.
   *
   *  An answer and feedback reach the agent as trusted text, so from an
   *  untrusted speaker only what the bridge drew is taken: a button by its
   *  id, with an option the agent itself offered, and nothing typed. */
  private actionOf(input: CardInput, speaker: Speaker): CardAction | undefined {
    const typed = speaker.trust === "trusted";
    if (!isButtonInput(input)) {
      if (!typed) return undefined;
      return input;
    }
    const drawn = this.buttons.get(input.buttonId);
    if (!drawn) return undefined;
    return {
      ...drawn,
      answer: drawn.answer ?? (typed ? input.answer?.trim() || undefined : undefined),
      feedback: drawn.feedback ?? (typed ? input.feedback?.trim() || undefined : undefined),
    };
  }

  private async handleCardAction(speaker: Speaker, input: CardInput): Promise<CardResult> {
    await this.claimOwner(speaker);
    if (speaker.subject !== this.rec.ownerSubject) {
      return { message: `Only ${this.ownerLabel()} can answer this.` };
    }
    try {
      await this.restoreQuestion();
    } catch (err) {
      // No token for the check: the question stays saved for the next try.
      this.deps.log.error("card action failed", { conversation: this.rec.conversationId, status: statusOf(err) });
      return { message: "Could not reach the agent. Please try again." };
    }
    const action = this.actionOf(input, speaker);
    if (!action || !this.live?.runId || action.runId !== this.live.runId) {
      return { card: resultCard("This is no longer open.") };
    }
    this.rec.lastActivityAt = this.now();
    const runId = action.runId;
    try {
      const client = await this.runClient();
      switch (action.verb) {
        case VERB.answer: {
          if (!action.interruptId) return { card: resultCard("This is no longer open.") };
          if (!action.answer) return { message: speaker.trust === "untrusted" ? UNTRUSTED_TYPED_ANSWER_TEXT : "Type an answer first." };
          this.clearQuestion();
          await client.resolveInterrupt(runId, action.interruptId, { answer: action.answer, resolvedBy: speaker.subject });
          return { card: resultCard(`Answered: ${action.answer}`) };
        }
        case VERB.decline:
          if (!action.interruptId) return { card: resultCard("This is no longer open.") };
          this.clearQuestion();
          await client.cancelInterrupt(runId, action.interruptId, { resolvedBy: speaker.subject });
          return { card: resultCard("Declined.") };
        case VERB.approve:
          this.buttons.clear();
          await client.reviewRun(runId, "approve");
          return { card: resultCard("Approved.") };
        case VERB.reject:
          this.buttons.clear();
          await client.reviewRun(runId, "reject", action.feedback ? { feedback: action.feedback } : {});
          return { card: resultCard(action.feedback ? "Sent back with your feedback." : "Rejected.") };
      }
    } catch (err) {
      const s = statusOf(err);
      if (s === 404 || s === 409) return { card: resultCard("This is no longer open.") };
      this.deps.log.error("card action failed", { conversation: this.rec.conversationId, run: runId, status: s });
      return { message: "Could not reach the agent. Please try again." };
    } finally {
      await this.save().catch(() => undefined);
    }
  }

  /** clearQuestion forgets the open question, in memory and in the record
   *  (saved with the record's next write). */
  private clearQuestion(): void {
    this.pending = undefined;
    this.buttons.clear();
    this.rec.question = undefined;
  }

  /** restoreQuestion takes back a question a restart (or a lost stream) left
   *  open (RFC HG §4.3), on the first message or card action after it. The
   *  saved question is checked against the run: still pending, its buttons
   *  and typed answers work again, and the run's stream is re-attached to
   *  show what it says once answered; gone, it is forgotten, and the message
   *  goes on as an ordinary one. A failed check forgets it too: the message
   *  then continues the session in a new run, as it did before questions
   *  were saved. */
  private async restoreQuestion(): Promise<void> {
    const q = this.rec.question;
    if (!q || this.live) return;
    const conversation = this.rec.conversationId;
    const forget = async (reason: string, status?: number) => {
      this.deps.log.info("question: the saved question is not restored", { conversation, reason, ...(status ? { status } : {}) });
      this.rec.question = undefined;
      await this.save();
    };
    if (!isStoredQuestion(q) || q.runId !== this.rec.runId) return forget("record");
    const client = await this.runClient();
    if (!client.listRunInterrupts || !client.streamRunByID) return forget("client");
    let open: boolean;
    try {
      const res = await client.listRunInterrupts(q.runId, { status: "pending" });
      open = (res.interrupts ?? []).some((i) => i.interrupt_id === q.interruptId && (i.status ?? "pending") === "pending");
    } catch (err) {
      return forget("check_failed", statusOf(err));
    }
    if (!open) return forget("gone");
    const live: Live = { abort: new AbortController(), runId: q.runId, agentId: this.rec.agentId, parked: false, started: Promise.resolve(), markStarted: () => undefined };
    this.live = live;
    this.pending = { runId: q.runId, interruptId: q.interruptId, options: [...q.options], allowOther: q.allowOther };
    this.buttons = new Map(Object.entries(q.buttons));
    this.deps.log.info("question: restored the saved question", { conversation, run: q.runId });
    void this.pump(afterQuestion(client.streamRunByID(q.runId, { signal: live.abort.signal }), q.interruptId), live);
  }

  private async resolve(p: PendingQuestion, answer: string, by: string): Promise<void> {
    try {
      const client = await this.runClient();
      await client.resolveInterrupt(p.runId, p.interruptId, { answer, resolvedBy: by });
    } catch (err) {
      const s = statusOf(err);
      if (s === 404 || s === 409) await this.say("That question is no longer open.");
      else throw err;
    }
  }

  /** cancelTurn stops the turn in progress. It reports false when there was
   *  none: the run was parked, waiting for the next message. */
  private async cancelTurn(reason: string): Promise<boolean> {
    const runId = this.live?.runId;
    if (!runId) return false;
    try {
      const client = await this.runClient();
      await client.cancelTurn(runId, { reason });
      return true;
    } catch (err) {
      // 409: the run was not mid-turn. Nothing to stop.
      if (statusOf(err) === 409) return false;
      this.deps.log.warn("cancel turn failed", { conversation: this.rec.conversationId, run: runId, status: statusOf(err) });
      return true;
    }
  }

  // ---- voice (RFC GA) ----

  private async handleVoice(speaker: Speaker, voice: VoiceIn): Promise<void> {
    const vc = this.deps.voice;
    // Not taken: a private chat hears why, a shared one stays quiet, as it
    // does for a photo or a sticker, unless the platform must answer.
    const notTaken = async () => {
      if (this.rec.scope === "personal" || this.deps.platform.answerEveryVoice) await this.say(VOICE_TEXT.unavailable);
    };
    if (!vc?.config.enabled || (speaker.trust === "untrusted" && !vc.config.untrusted)) {
      await notTaken();
      return;
    }
    this.rec.lastActivityAt = this.now();
    await this.claimOwner(speaker);
    // The queue an untrusted transcript would wait in is checked before the
    // download and the transcription are paid for, not after.
    if (speaker.trust === "untrusted" && this.deferredFull()) {
      await this.say(DEFERRED_FULL_TEXT);
      return;
    }
    const cfg = vc.config;
    if ((voice.seconds !== undefined && voice.seconds > cfg.maxSeconds) || (voice.bytes !== undefined && voice.bytes > cfg.maxBytes)) {
      await this.say(VOICE_TEXT.tooLong(cfg.maxSeconds));
      return;
    }
    const client = await this.runClient();
    if (!hasVoice(client)) {
      this.deps.log.warn("voice: the loomcycle client has no speech calls", { conversation: this.rec.conversationId });
      await notTaken();
      return;
    }
    let surfaces: { speech: boolean; transcription: boolean };
    try {
      surfaces = await vc.info.surfacesOf(this.rec.runSubject, client);
    } catch (err) {
      this.deps.log.warn("voice: could not read the caller's surfaces", { conversation: this.rec.conversationId, status: statusOf(err) });
      await this.say(VOICE_TEXT.failed);
      return;
    }
    if (!surfaces.transcription) {
      // The operator has no transcription engine, or did not grant the
      // bridge's tokens the surface (the gate's issued_token.surfaces).
      this.deps.log.info("voice: transcription is not available to this conversation", { conversation: this.rec.conversationId });
      await notTaken();
      return;
    }

    void vc.port.indicate?.(this.rec.ref, "listening").catch(() => undefined);
    let audio: { bytes: Uint8Array; mime: string; name?: string };
    try {
      audio = await vc.port.download(voice, cfg.maxBytes, AbortSignal.timeout(VOICE_DOWNLOAD_MS));
    } catch (err) {
      this.deps.log.warn("voice: download failed", { conversation: this.rec.conversationId, kind: voice.kind, error: (err as Error)?.name });
      await this.say(VOICE_TEXT.download);
      return;
    }

    // Only the operator's BRIDGE_VOICE_LANGUAGE is a hint. A platform's
    // locale is the app's UI language, which says nothing about the language
    // a person speaks: an English UI sending Russian speech is common.
    const hint = cfg.language;
    let heard: { text: string; language?: string };
    try {
      heard = await this.transcribe(client, audio, hint);
    } catch (err) {
      const status = statusOf(err);
      this.deps.log.warn("voice: transcription failed", { conversation: this.rec.conversationId, status });
      if (status === 403) vc.info.forget(this.rec.runSubject);
      if (status === 413) await this.say(VOICE_TEXT.tooLong(cfg.maxSeconds));
      else if (status === 429 || status === 401) await this.say(friendlyError(status));
      else await this.say(VOICE_TEXT.failed);
      return;
    }
    const text = heard.text.trim();
    if (!text) {
      await this.say(VOICE_TEXT.empty);
      return;
    }
    if (cfg.echo) await this.say(echoLine(text));
    await this.deliver(speaker, text, { voice: true });
  }

  /** transcribe asks loomcycle for the text, with the language hint when
   *  there is one; a hint the deployment refuses is dropped, not fatal. */
  private async transcribe(client: VoiceClient, audio: { bytes: Uint8Array; mime: string; name?: string }, hint: string | undefined) {
    const opts = { contentType: audio.mime, ...(audio.name ? { filename: audio.name } : {}) };
    try {
      return await client.transcribe(audio.bytes, hint ? { ...opts, language: hint } : opts);
    } catch (err) {
      if (!hint || statusOf(err) !== 400 || codeOf(err) !== "unsupported_language") throw err;
      return client.transcribe(audio.bytes, opts);
    }
  }

  /** speakTurn voices the turn that just ended, when the reply mode says so.
   *  It runs beside the conversation, not in its queue: the text is already
   *  posted, and the next message need not wait for the audio. */
  private speakTurn(): void {
    const text = this.turnText;
    const input = this.turnInput;
    this.clearTurnText();
    const vc = this.deps.voice;
    if (!vc || !text.trim()) return;
    const mode = this.rec.voice ?? vc.config.reply;
    if (mode === "never" || (mode === "mirror" && !input.voice)) return;
    void this.speak(vc, text).catch((err: unknown) => {
      if (err instanceof VoiceRefusedError) {
        // The platform refused a voice message here (a person's privacy
        // setting, a permission): stop trying until someone asks again.
        this.deps.log.info("voice: the platform refused a voice reply; replies here stay text", { conversation: this.rec.conversationId });
        void this.serial(async () => {
          this.rec.voice = "never";
          await this.save();
        }).catch(() => undefined);
        return;
      }
      this.deps.log.warn("voice: speaking the reply failed", { conversation: this.rec.conversationId, status: statusOf(err), error: (err as Error)?.name });
    });
  }

  private async speak(vc: NonNullable<ConversationDeps<TRef>["voice"]>, text: string): Promise<void> {
    const port = vc.port;
    if (!port.sendVoice || port.capabilities.out === "none") return;
    const client = await this.runClient();
    if (!hasVoice(client)) return;
    if (!(await vc.info.surfacesOf(this.rec.runSubject, client)).speech) return;
    const info = await vc.info.infoOf(this.rec.runSubject, client);
    const format = pickFormat(port.capabilities, info);
    if (!format) {
      this.deps.log.info("voice: no audio format this platform shows as voice; set speech.encode and speech.format in loomcycle", {
        conversation: this.rec.conversationId,
        offered: info.speech?.formats ?? [],
      });
      return;
    }
    const part = spokenPart(text, vc.config.replyMaxChars);
    if (!part.text) return;
    // No language: loomcycle picks the voice from the reply's own script
    // (Ukrainian letters, other Cyrillic, Latin) among the languages it has.
    // The agent may answer in another language than it was asked in, and the
    // transcript's language is not reliable (an engine can mislabel a clip).
    void port.indicate?.(this.rec.ref, "speaking").catch(() => undefined);
    const audio = await client.speech(part.text, { format });
    if (audio.bytes.length > port.capabilities.maxUploadBytes) {
      this.deps.log.info("voice: the spoken reply is larger than the platform takes", { conversation: this.rec.conversationId, bytes: audio.bytes.length });
      return;
    }
    const label = part.partial ? `${vc.config.label} · ${VOICE_TEXT.partial}` : vc.config.label;
    await port.sendVoice(this.rec.ref, { bytes: audio.bytes, mime: audio.contentType, seconds: audio.seconds, label });
  }

  private async voiceCommand(command: Command): Promise<void> {
    const vc = this.deps.voice;
    if (!vc) {
      await this.say("Voice messages aren't turned on for this bot.");
      return;
    }
    const speaks = Boolean(vc.port.sendVoice) && vc.port.capabilities.out !== "none";
    if (command !== "voice") {
      this.rec.voice = command === "voice on" ? "always" : command === "voice off" ? "never" : "mirror";
      await this.save();
    }
    if (!speaks) {
      await this.say(`${this.deps.platform.label} takes voice messages here, but replies come as text.`);
      return;
    }
    const mode = this.rec.voice ?? vc.config.reply;
    await this.say(
      mode === "always"
        ? "Replies here come with a voice message. /voice off for text only, /voice auto to answer only voice with voice."
        : mode === "never"
          ? "Replies here are text only. /voice on to hear every reply, /voice auto to answer voice with voice."
          : "A voice message gets a spoken reply as well. /voice on to hear every reply, /voice off for text only.",
    );
  }

  // ---- files (RFC HE) ----

  /** handleFiles takes the files one message carries. Each is checked
   *  (type, size, bytes), downloaded into memory, put into the live run's
   *  inbox with the conversation's own token, and the agent is told the text
   *  and the files' inbox refs in one message. Nothing about a file but what
   *  loomcycle answered the put with reaches the agent; neither its bytes
   *  nor its link, and the logs never carry its name or link.
   *
   *  A run's inbox exists only once the run does, so with no live run the
   *  run is started first, with the text and a line saying files follow, and
   *  the files go in as the next message: two turns, not the RFC's one. */
  private async handleFiles(speaker: Speaker, files: readonly FileIn[], raw: string): Promise<void> {
    const fc = this.deps.files;
    // Files off: the text alone, exactly as a message without attachments.
    if (!fc) {
      await this.handleMessage(speaker, raw);
      return;
    }
    let text = raw.trim();
    // A command typed beside files is a command, taken first.
    if (text && parseCommand(text)) {
      await this.handleMessage(speaker, text);
      text = "";
    }
    if (files.length === 0) {
      if (text) await this.handleMessage(speaker, text);
      return;
    }
    this.rec.lastActivityAt = this.now();
    await this.claimOwner(speaker);
    const conversation = this.rec.conversationId;
    const refuseAll = async (line: string, reason: string, deliverText: boolean) => {
      this.deps.log.info("files: refused", { conversation, reason, count: files.length });
      await this.say(line);
      if (deliverText && text) await this.deliver(speaker, text, undefined);
    };
    // Personal scope only: in a shared chat the run is the conversation's,
    // not the person's, and its inbox would be everyone's.
    if (this.rec.scope !== "personal") return refuseAll(FILE_TEXT.personalOnly, "shared", true);
    // An untrusted speaker's text reaches the agent only as an untrusted
    // block, which a live run's input cannot carry; neither can its files.
    if (speaker.trust === "untrusted") return refuseAll(FILE_TEXT.unavailable, "untrusted", true);
    // The text would answer the open question; the person sends both again.
    await this.restoreQuestion();
    if (this.pending && this.pending.runId === this.live?.runId) return refuseAll(FILE_TEXT.answerFirst, "question_open", false);

    const client = await this.runClient();
    if (!hasFiles(client)) {
      this.deps.log.warn("files: the loomcycle client has no putInboxFile; files need @loomcycle/client 1.168.0 or later", { conversation });
      return refuseAll(FILE_TEXT.unavailable, "client", true);
    }
    const cfg = fc.config;
    const refused = new Map<FileRefusal, number>();
    const refuse = (reason: FileRefusal, detail: Record<string, unknown>) => {
      refused.set(reason, (refused.get(reason) ?? 0) + 1);
      this.deps.log.warn("files: refused", { conversation, reason, ...detail });
    };
    const taken = files.slice(0, cfg.maxCount);
    const skipped = files.length - taken.length;
    const checked: CheckedFile[] = [];
    for (const f of taken) {
      const c = await this.checkFile(f, fc, refuse);
      if (c) checked.push(c);
    }
    if (skipped > 0) {
      this.deps.log.info("files: refused", { conversation, reason: "count", count: skipped });
      await this.say(FILE_TEXT.count(skipped, cfg.maxCount));
    }
    await this.sayRefusals(refused, cfg);
    if (checked.length === 0) {
      if (text) await this.deliver(speaker, text, undefined);
      return;
    }
    await this.putFiles(speaker, client, checked, text, refuse);
    await this.sayRefusals(refused, cfg);
  }

  /** checkFile downloads a file and checks it, or refuses it and says why in
   *  the log: the reason, the declared type when it is one the bridge knows,
   *  the size, the download's own reason. Never the name or the link. */
  private async checkFile(
    f: FileIn,
    fc: NonNullable<ConversationDeps<TRef>["files"]>,
    refuse: (reason: FileRefusal, detail: Record<string, unknown>) => void,
  ): Promise<CheckedFile | undefined> {
    const cfg = fc.config;
    const type = declaredType(f);
    if (!type || !cfg.types.includes(type)) {
      refuse("type", { type: logType(type), cause: type ? "not_taken" : "unknown" });
      return undefined;
    }
    if (f.bytes !== undefined && f.bytes > cfg.maxBytes) {
      refuse("too_big", { type, bytes: f.bytes, cause: "declared" });
      return undefined;
    }
    let bytes: Uint8Array;
    try {
      ({ bytes } = await fc.port.download(f, cfg.maxBytes, AbortSignal.timeout(FILE_DOWNLOAD_MS)));
    } catch (err) {
      const cause = (err as { reason?: unknown } | null)?.reason;
      refuse(cause === "size" ? "too_big" : "download", {
        type,
        error: (err as Error)?.name,
        ...(typeof cause === "string" ? { cause } : {}),
      });
      return undefined;
    }
    // A port that read past the cap is a port bug; the cap still holds.
    if (bytes.byteLength > cfg.maxBytes) {
      refuse("too_big", { type, bytes: bytes.byteLength, cause: "read" });
      return undefined;
    }
    if (!sniff(type, bytes)) {
      refuse("type", { type, bytes: bytes.byteLength, cause: "content" });
      return undefined;
    }
    return { name: putName(f.name, type), type, mime: FILE_TYPES[type]!.mime, bytes };
  }

  /** putFiles puts the checked files into the live run's inbox, starting the
   *  run first when none is live, and tells the agent. */
  private async putFiles(
    speaker: Speaker,
    client: RunClient & FileClient,
    files: CheckedFile[],
    text: string,
    refuse: (reason: FileRefusal, detail: Record<string, unknown>) => void,
  ): Promise<void> {
    const conversation = this.rec.conversationId;
    // announced: the text and a line saying files follow started the run.
    let announced = false;
    const startForFiles = async () => {
      await this.startRun({ type: "trusted-text", text: joinLines(text, announceLine(files.length)) });
      announced = true;
    };
    if (!this.live?.runId) await startForFiles();
    let results: InboxPutResult[] = [];
    let fails: Array<[FileRefusal, Record<string, unknown>]> = [];
    for (let attempt = 0; attempt < 2; attempt++) {
      // No run id: the run did not start, and startRun's stream said why.
      const runId = this.live?.runId;
      if (!runId) return;
      results = [];
      fails = [];
      let ended = false;
      for (const f of files) {
        try {
          const r = putResultOf(await client.putInboxFile(runId, f.name, f.bytes, { contentType: f.mime, signal: AbortSignal.timeout(FILE_DOWNLOAD_MS) }));
          if (r) results.push(r);
          else fails.push(["failed", { type: f.type, cause: "answer" }]);
        } catch (err) {
          const status = statusOf(err);
          // The run ended between its last event and this message: its
          // inbox is gone with it. Start a new run and put them there.
          if ((status === 404 || status === 409) && !announced) {
            ended = true;
            break;
          }
          const code = codeOf(err);
          if (status === 403) this.deps.log.warn("files: loomcycle refused the put; grant the bridge's tokens the inbox_put surface (a gate's issued_token.surfaces)", { conversation, code });
          if (status === 401) this.deps.broker.forget(this.rec.runSubject);
          fails.push([putRefusal(status, code), { type: f.type, bytes: f.bytes.byteLength, status, ...(code ? { code } : {}) }]);
        }
      }
      if (!ended) break;
      this.dropLive();
      await startForFiles();
    }
    for (const [reason, detail] of fails) refuse(reason, detail);

    // What the person typed (unless it already started the run), then each
    // file as an untrusted block, then the bridge's own note of files that
    // were announced but not put.
    const said = !announced && text ? text : "";
    const missing = announced && results.length < files.length ? missingLine(files.length - results.length) : "";
    const live = this.live;
    if ((!said && !missing && results.length === 0) || !live?.runId) return;
    try {
      await this.sendFiles(client, live.runId, said, results, missing);
    } catch (err) {
      const s = statusOf(err);
      if (s !== 404 && s !== 409) throw err;
      // The run ended after the put, and its inbox with it.
      this.dropLive();
      this.deps.log.warn("files: the run ended before the agent was told", { conversation, status: s, count: results.length });
      if (results.length > 0) await this.say(FILE_TEXT.failed(results.length));
      if (!announced && text) await this.deliver(speaker, text, undefined);
      return;
    }
    this.deps.log.info("files: delivered", { conversation, run: live.runId, count: results.length, turns: announced ? 2 : 1 });
    this.turnInput = { voice: false };
    if (live.parked) this.clearTurnText();
    live.parked = false;
    await this.save();
  }

  /** sendFiles tells the agent in one input call: the text as trusted text
   *  and each file as an untrusted block of kind attached_file. A loomcycle
   *  older than 1.168 takes text only and refuses a turn without it (400 or
   *  422); for that server alone the files go as trusted lines under a fixed
   *  header that says their contents are unverified. */
  private async sendFiles(client: RunClient, runId: string, said: string, results: InboxPutResult[], missing: string): Promise<void> {
    if (results.length > 0) {
      const blocks: InputBlock[] = [
        ...(said ? [{ type: "trusted-text" as const, text: said }] : []),
        ...results.map(fileBlock),
        ...(missing ? [{ type: "trusted-text" as const, text: missing }] : []),
      ];
      try {
        // The client with putInboxFile (checked by hasFiles) is the release
        // whose sendRunInput takes blocks.
        await (client as unknown as BlockInputClient).sendRunInput(runId, blocks);
        return;
      } catch (err) {
        const s = statusOf(err);
        if (s !== 400 && s !== 422) throw err;
        this.deps.log.warn("files: loomcycle took no input blocks; told the agent in lines instead (needs loomcycle 1.168)", {
          conversation: this.rec.conversationId,
          status: s,
        });
      }
    }
    const lines = [said, ...(results.length > 0 ? [ATTACHED_FILES_HEADER, ...results.map(fileLine)] : []), missing].filter(Boolean);
    await client.sendRunInput(runId, lines.join("\n"));
  }

  /** sayRefusals says each reason once, counting its files, and forgets them. */
  private async sayRefusals(refused: Map<FileRefusal, number>, cfg: FilesConfig): Promise<void> {
    for (const [reason, n] of refused) await this.say(refusalText(reason, n, cfg));
    refused.clear();
  }

  private dropLive(): void {
    this.live?.abort.abort();
    this.live = undefined;
    this.clearQuestion();
    this.rec.runId = undefined;
    this.rec.agentId = undefined;
  }

  private async endRun(reason: string): Promise<void> {
    const agentId = this.live?.agentId ?? this.rec.agentId;
    this.dropLive();
    this.deferred = [];
    await this.finishTurn().catch(() => undefined);
    if (agentId) {
      const client = await this.runClient();
      await client.cancelAgent(agentId, { reason: this.reason(reason) }).catch(() => undefined);
    }
    await this.save();
  }
}

/** afterQuestion is a re-attached run's stream from just after the question
 *  it waits on. The re-attach replays the whole run first, which the chat
 *  has already seen, so everything up to that question's own
 *  interruption_pending is dropped, but for the frames that name the run. */
export async function* afterQuestion(events: AsyncIterable<AgentEvent>, interruptId: string): AsyncIterable<AgentEvent> {
  let past = false;
  for await (const ev of events) {
    if (past || ev.type === "agent" || ev.type === "session") yield ev;
    else if (ev.type === "interruption_pending" && ev.interruption?.interrupt_id === interruptId) past = true;
  }
}

/** isStoredQuestion checks a question read back from the store before it is
 *  trusted to draw buttons: the file is the operator's, but a hand edit or
 *  a record from another version must not become a card action. */
export function isStoredQuestion(q: unknown): q is StoredQuestion {
  const r = q as Partial<StoredQuestion> | null;
  if (!r || typeof r !== "object" || typeof r.runId !== "string" || typeof r.interruptId !== "string" || typeof r.allowOther !== "boolean") return false;
  if (!Array.isArray(r.options) || r.options.length > MAX_OPTIONS || !r.options.every((o) => typeof o === "string")) return false;
  if (!r.buttons || typeof r.buttons !== "object" || Array.isArray(r.buttons)) return false;
  const actions = Object.values(r.buttons);
  if (actions.length > MAX_OPTION_BUTTONS + 1) return false;
  return actions.every(
    (a) =>
      !!a &&
      typeof a === "object" &&
      (a.verb === VERB.answer || a.verb === VERB.decline) &&
      a.runId === r.runId &&
      a.interruptId === r.interruptId &&
      (a.answer === undefined || (typeof a.answer === "string" && r.options!.includes(a.answer))),
  );
}

function isVoiceSetting(c: Command | undefined): boolean {
  return c === "voice on" || c === "voice off" || c === "voice auto";
}

/** hasVoice reports whether a client has the speech calls (a client double
 *  written before voice does not). */
function hasVoice(c: Partial<VoiceClient>): c is VoiceClient {
  return typeof c.transcribe === "function" && typeof c.speech === "function" && typeof c.speechInfo === "function" && typeof c.whoami === "function";
}

/** joinLines is text, a blank line and line; line alone when text is empty. */
function joinLines(text: string, line: string): string {
  return text ? `${text}\n\n${line}` : line;
}

/** The longest name the bridge hands loomcycle; loomcycle cuts it further. */
const PUT_NAME_MAX = 200;

/** putName is the name a file is put under: the platform's base name, with
 *  the checked type as its extension so loomcycle files it by what the bytes
 *  are. loomcycle sanitises it again and answers with what it kept. */
export function putName(name: string | undefined, type: string): string {
  let base = (name ?? "").split(/[\\/]/).pop()?.trim() ?? "";
  if (extensionOf(base) !== type) base = base ? `${base}.${type}` : `file.${type}`;
  if (base.length > PUT_NAME_MAX) base = `${base.slice(0, PUT_NAME_MAX - type.length - 1)}.${type}`;
  return base;
}

/** putRefusal is why a put loomcycle refused is refused to the person. */
function putRefusal(status: number | undefined, code: string | undefined): FileRefusal {
  if (status === 413) return code === "inbox_full" ? "full" : "too_big";
  if (status === 403) return "unavailable";
  return "failed";
}

/** codeOf is an error's loomcycle error code, when it carries one. */
function codeOf(err: unknown): string | undefined {
  const e = err as { code?: unknown; body?: { code?: unknown } } | null;
  const c = e?.code ?? e?.body?.code;
  return typeof c === "string" ? c : undefined;
}
