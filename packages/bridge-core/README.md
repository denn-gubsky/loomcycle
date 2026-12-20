# @loomcycle/bridge-core

The shared core of the [loomcycle](https://github.com/denn-gubsky/loomcycle) bridges. A bridge connects one chat platform to a loomcycle interactive agent. Each person who talks to it is their own loomcycle user, with their own runs, memory, history and rate limit. A group chat or channel is a loomcycle user of its own. A person has a token budget of their own only when loomcycle holds one for them: a per-user token limit, which a gate's `identity_map.new_user.budget` writes for every user it creates (below).

You install a platform package, not this one:

| Package | Platform |
|---|---|
| `@loomcycle/bridge-teams` | Microsoft Teams |
| `@loomcycle/bridge-slack` | Slack |
| `@loomcycle/bridge-telegram` | Telegram |
| `@loomcycle/bridge-discord` | Discord |

This package is for writing one more.

## What the core does

- **Per-user tokens.** The bridge holds one `substrate:tenant` token. It registers each person as a loomcycle user, `<platform>-<id>`. It mints each of them a short-lived token that can start only the configured agent, interactively, at a bounded rate. Tokens are kept in memory only; a restart mints fresh ones. A platform package can instead run the bridge as a loomcycle **gate** (below), which holds no loomcycle token at all.
- **Conversations.** One conversation drives one interactive run at a time. A second message steers the live run. After a restart, the next message continues the stored session in a new run, so nothing is replayed. When loomcycle restarts under a live run instead, the run's stream breaks: the person is told the connection was interrupted, and their next message ends the run loomcycle resumed and continues the session. While loomcycle still answers `409 session_busy` (the session is held a moment after a run is ended), the bridge starts the run again after 0.5, 1 and 2 s before giving up.
- **Turns.** Where the platform can stream, the answer shows as it is written. Elsewhere the bridge shows a typing indicator, then sends one message per turn, split at the platform's size limit.
- **Cards.** A question the agent asks, and an answer held for review, are sent as platform-neutral cards: a question with up to 20 options, numbered in its text, with buttons for the first six (see [Questions](#questions)), or a review with approve and send-back. The platform package renders them. Each button has a short id, so a platform with a small button payload sends only the id.
- **Commands.** `/new`, `/stop`, `/help`, as the whole message, and `/voice on|off|auto` on a bridge that takes voice messages. In a shared chat only the person who started the conversation may `/new`, `/stop`, change `/voice` or answer a card. A platform package may give `/help` its own text.
- **Voice messages** (opt-in, below). A voice note is transcribed by loomcycle and answered like the same words typed; a reply can be spoken back.
- **Idle sweep.** A run nobody has written to for `BRIDGE_IDLE_MINUTES` is ended; its session is kept.
- **`GET /healthz`.** When the bridge last heard from the platform, sent to it, and called loomcycle. Times only.

## Questions

When the agent asks a question (the Interruption tool's `ask`), the bridge sends a question card (RFC HG).

- **Numbered options.** A question with options lists every one of them, up to 20, numbered in the card's text (`1. Yes`, `2. No`, …), then "Reply with a number, or tap a button." The first six also get a button, then **Decline**. The numbered text is in the card's `context`, so every platform shows it the same way. A question without options asks for a free-text answer, as before.
- **Recommended options.** When the agent gave its options levels (`recommended` on the `interruption_pending` event, loomcycle with RFC IQ), a marked option's line ends with "(recommended)" from 0.9 up, or "(acceptable)" from 0.5 up to 0.9. Its button carries the band as `emphasis` (`strong`, `good` or `slight`), which a platform maps to the button styles it has. The label is shown only: the answer is still the option's own text, nothing is chosen for the person, and a question with no levels looks as before.
- **Typed answers.** While the question is open, a reply from the conversation's owner is read in this order: a number from 1 to n (spaces around it and a trailing `.` or `)` are fine), then an option's exact text ignoring case. When the question allows an answer of the person's own (`allow_other` on the `interruption_pending` event, loomcycle with RFC HG), any other reply, a voice message's transcript too, is that answer, up to 4000 characters, and the card says "Reply with a number or type your own answer, or tap a button." Otherwise the bridge answers "Please reply with a number from 1 to n." and the question stays open. A loomcycle that sends no `allow_other` is read as not allowing one. Anyone else's message goes to the agent as usual.
- **Untrusted speakers** may answer by number or by an option's text, as by pressing a button, but never with an answer of their own.
- **After a restart.** With `BRIDGE_STORE=file:<path>`, the open question (its run and interrupt ids, the options, `allow_other` and the buttons drawn for it) is kept in the conversation record until it is answered, declined, or the run ends. The first message or button press after a restart asks loomcycle whether the run still waits on it (`GET /v1/runs/{run_id}/interrupts?status=pending`). If it does, the card's buttons and typed answers work again, and the bridge re-attaches to the run's stream (`GET /v1/runs/{run_id}/stream`) to show what the agent says once it is answered; the replay up to the question is skipped. If it does not, the question is forgotten and the message goes on as an ordinary one, continuing the session in a new run. With `BRIDGE_STORE=memory` nothing survives a restart. A run started with no trace (its events not stored) cannot be replayed, so after a restart its answer is not shown in the chat.

## Trust

A platform package marks each speaker `trusted` or `untrusted`.

- **Trusted** text is part of the agent's prompt: a 1:1 chat, or a shared chat inside an allow-listed workspace.
- **Untrusted** text is sent as an untrusted block. The agent reads it as data, and it never reaches memory.

loomcycle's input to a live run takes only trusted text, so the core never steers a run with untrusted text. A parked run is ended and its session continued with the block. A run mid-turn gets the block when the turn ends.

An untrusted speaker may pick an option the agent offered, decline, approve or send back. They cannot type an answer or feedback, since those reach the agent as trusted text.

## Configuration

Every bridge reads these, then its platform's own:

| Variable | Meaning | Default |
|---|---|---|
| `LOOMCYCLE_BASE_URL` | loomcycle's URL: `https://`, or `http://` to localhost | required |
| `BRIDGE_ALLOW_INSECURE_LOOMCYCLE` | `1` accepts an `http://` `LOOMCYCLE_BASE_URL` to another host, when the bridge reaches loomcycle over a private network (`http://loomcycle:8787` in a compose file). The bridge's tokens travel in clear on that link | unset |
| `LOOMCYCLE_TOKEN` | The bridge's `substrate:tenant` token | required |
| `BRIDGE_AGENT` | The loomcycle agent every conversation runs | required |
| `BRIDGE_TOKEN_TTL_SECONDS` | Lifetime of a user's token | `43200` |
| `BRIDGE_RATE_PER_MINUTE`, `BRIDGE_RATE_BURST` | Runs a user may start per minute, and the burst | `6`, `10` |
| `BRIDGE_USER_ACCESS_MODE` | `isolated` (a user sees only their own data) or `tenant` | `isolated` |
| `BRIDGE_IDLE_MINUTES` | End a conversation's run after this long without a message; the next message continues it | `1440` |
| `BRIDGE_STORE` | `memory`, or `file:<path>` to survive restarts on one instance | `memory` |
| `BRIDGE_DEV` | `1` turns the platform's request authentication off, for local testing only. The bridge refuses to start with it on a gate (`BRIDGE_GATE`) or bound beyond loopback | unset |
| `PORT` | Listen port | per platform |
| `BRIDGE_BIND` | The address the listener binds. Unset, every interface (a container publishing its port needs that); with `BRIDGE_DEV=1`, `127.0.0.1`, and only a loopback address is accepted | unset |

## Voice messages

With `BRIDGE_VOICE=1`, on a platform package that supports it, a person can send a voice note instead of typing, and hear the reply as a voice note (RFC GA). The bridge uses loomcycle's speech routes with the **conversation's own token**, so the person's budget, access rules and usage rows apply:

1. Check the recording's length and size from the platform's metadata, **before** downloading it.
2. Download it with the platform's credential, from the platform's own file host only. It stays in memory for one request.
3. Transcribe it (`POST /v1/audio/transcriptions`). Only `BRIDGE_VOICE_LANGUAGE` is sent as a hint: a platform's language for the speaker is the app's UI language, not the language they speak.
4. Give the agent the text with the line `(voice message)` before it. The text goes the way typed text goes: a trusted speaker's into the prompt, an untrusted speaker's as an untrusted block. It is never read as a command.
5. When the turn ends, speak the reply (`POST /v1/audio/speech`) and post it as the platform's voice message, labelled "AI voice". The text reply is always sent as well. No language is sent: loomcycle picks the voice from the reply's own script (Ukrainian letters, other Cyrillic, Latin) among the languages it has, so a reply in another language than the question, or a transcript the engine mislabelled, still gets the right voice.

| Variable | Meaning | Default |
|---|---|---|
| `BRIDGE_VOICE` | `1` turns voice messages on | unset (off) |
| `BRIDGE_VOICE_REPLY` | `mirror` (a voice message gets a spoken reply), `always`, or `never`. A conversation's `/voice` overrides it. | `mirror` |
| `BRIDGE_VOICE_UNTRUSTED` | `0` keeps untrusted speakers (a public group) to text | `1` |
| `BRIDGE_VOICE_MAX_SECONDS` | Longest voice message taken | `120` |
| `BRIDGE_VOICE_MAX_BYTES` | Largest download | `8388608` |
| `BRIDGE_VOICE_REPLY_MAX_CHARS` | Longest stretch of a reply that is spoken. A longer reply is spoken up to here, cut at a sentence, and labelled "first part" | `1500` |
| `BRIDGE_VOICE_ECHO` | `1` quotes what was heard (`🎙 "…"`) before the agent answers | unset (off) |
| `BRIDGE_VOICE_LABEL` | Says a spoken reply is generated; never empty | `AI voice` |
| `BRIDGE_VOICE_LANGUAGE` | A transcription hint (`en`, `uk`) for a deployment whose speakers use one language. A language the deployment does not list is dropped. | unset |

**What loomcycle needs.**

- **Engines.** The `speech:` and `transcription.stt:` engines. For spoken replies on Telegram and Discord, `speech.encode` (an ffmpeg Opus command) with `speech.format: ogg`: those platforms show only Opus as a voice note. Without it, replies stay text.
- **A grant on each user token.** loomcycle 1.141 or later. A user token is limited to the bridge's agent, so it reaches the speech routes only when granted them (`surfaces`):
  - The bridge asks for `speech` and `transcription`, or `transcription` alone on a platform that takes voice in only.
  - For a gate bridge, add `surfaces: [speech, transcription]` to the gate's `issued_token` in loomcycle; without it the gate grants none, and the bridge stays on text.
- **Rate.** Each voice turn takes three starts from the user's rate: transcribe, run, speak. Raise `BRIDGE_RATE_PER_MINUTE` (at least `12`) when voice is on.

**When a voice message is not taken,** a private chat hears "I can only read text for now." and a group stays quiet. That happens when voice is off, the speaker is untrusted and `BRIDGE_VOICE_UNTRUSTED=0`, or loomcycle reports no transcription for the conversation (`effective.surfaces.transcription` in `GET /v1/_me`, cached ten minutes).

**When a spoken reply is refused by the platform** (a person's privacy setting, a missing permission), spoken replies stop in that conversation until someone sends `/voice on`.

### As a loomcycle gate

A platform package that opts in (`loadSharedConfig(reader, { port, gate: true })`) runs the bridge as an external gate of loomcycle. The bridge then holds no loomcycle token. It signs who is talking with its own key, and loomcycle checks the signature, provisions the user by the gate's `identity_map`, and issues the short-lived token. What a new user may reach, and which groups they join, is set in loomcycle, not in the bridge.

| Variable | Meaning |
|---|---|
| `BRIDGE_GATE` | The gate's name in loomcycle's `auth.gates`. A person is the loomcycle user `<gate>:<id>`. |
| `BRIDGE_GATE_AUDIENCE` | loomcycle's `LOOMCYCLE_PUBLIC_URL`, which every signed assertion names. `https://`, or `http://` to localhost only. |
| `BRIDGE_GATE_KEY` | The bridge's Ed25519 or ES256 private key, as a JWK. loomcycle holds only the public half, pinned in the gate's `public_key`. |
| `BRIDGE_GATE_SECRET` | Instead of a key pair, an HMAC secret shared with a co-located loomcycle (`hmac_secret_env` in the gate). Set one of the two. |
| `BRIDGE_GATE_KEY_ID` | The `kid` sent in each assertion's header; defaults to the JWK's own `kid`. When both sides name one, loomcycle refuses a mismatch. Optional. |
| `BRIDGE_GATE_SYNC_HOURS` | How often the bridge reconciles its users with loomcycle (below), in hours; `0` turns it off. Default `6`. |
| `BRIDGE_RECONCILE_MAX_REVOKES` | The most people one reconciliation round may revoke; a round over it revokes nobody. Default: under ten people served, half (at least one); otherwise 10%, at least five. |

`LOOMCYCLE_TOKEN` and `BRIDGE_USER_ACCESS_MODE` are refused in this mode: the first would be an unused credential left deployed, and the second is the gate's `identity_map.new_user.access_mode` in loomcycle. The matching loomcycle side:

```yaml
auth:
  gates:
    telegram:
      kind: external
      public_key: { kty: OKP, crv: Ed25519, x: "<the bridge key's public x>" }
      issued_token: { ttl: 12h, agents: [helper], overrides: [interactive] }
      identity_map:
        tenant: acme
        provision: auto
        new_user: { budget: { soft_limit: 500000, hard_limit: 1000000 } }   # tokens a month, per user
```

`issued_token` is required: it is the most any token loomcycle issues this gate's users may do, and whoever holds the gate's key can ask for exactly that much. A gate without it does not load; write `issued_token: unrestricted` to give the tokens their user's whole member reach. `new_user.budget` is written as each new user's token limit (soft warns, hard refuses new runs), so an open bot cannot be used to make uncapped users; a limit an operator set for the user first is kept.

**Leavers.** When the platform says a person is gone (they blocked the bot, were deactivated, uninstalled the app), the bridge revokes them in loomcycle: disabled at once, then removed by the gate's removal policy. A revoke loomcycle does not take is answered to the platform with an error, so it delivers the event again, and it is also kept beside the store (`<path>.revokes.json` with `BRIDGE_STORE=file:<path>`, else in memory) and retried by the bridge itself, from a minute up to hourly, after a restart too. A kept revoke is never dropped because loomcycle refuses it: loomcycle answers an unknown or already-removed person with success, so a refusal means a key, gate name or setting is wrong, and every retry that stays refused is logged at error. It is dropped only when that person writes to the bot again 1:1 (text, a voice message, or a card press), in a message the platform dates after the revoke first failed (they came back): speaking in a group does not count, and neither does a message the platform gives no date for. A platform package passes the date as `{ sentAt }`, the last argument of `onMessage`, `onVoice` and `onCardAction`: Telegram's `message.date`, Slack's `ts` (a press's `action_ts`), the Discord interaction's snowflake id, the Teams activity's `timestamp`. Telegram dates no button press, so on Telegram a card press never drops one. Note the asymmetry: a revoke loomcycle took is undone only by an operator (`reactivate: operator`), while one still kept by the bridge is undone by the person writing to the bot 1:1 again.

**Reconciliation.** A platform that can list its people (Slack) also reconciles, a few minutes after start and then every `BRIDGE_GATE_SYNC_HOURS`: each person the bridge served 1:1 (a person who is a conversation's run identity in its store) whom the platform no longer lists is revoked through the normal revoke path, as if the platform had reported them gone, so the gate's removal policy applies (and a failed one is kept as above); their conversations leave the store. `BRIDGE_GATE_SYNC_HOURS=0` turns it off. It acts only on that evidence: a user the store does not know is never touched, so a lost or replaced store revokes nobody, and a shared conversation's own user is never revoked. People who only spoke in shared conversations are not loomcycle users of this gate (the conversation is) and are not part of it. A round that would revoke more than `BRIDGE_RECONCILE_MAX_REVOKES` (default: with fewer than ten people served, half of them and at least one; otherwise 10%, at least five) revokes nobody and says so at error every round: a member list read wrongly looks exactly like everyone leaving. Raise the setting to apply a real mass departure. A round that would revoke every person served (two or more) is never applied, whatever the setting; revoke them by hand if they really all left. A platform whose ids say more than its member list can match gives the key it lists people under (`memberKey`): Slack compares by user id, because the team an event names a person by can differ from the `team_id` `users.list` gives under Enterprise Grid. With the memory store the bridge starts empty after every restart, so reconciliation has nothing to go on until people write again; use `BRIDGE_STORE=file:<path>`.

**The store holds personal data, and loomcycle's erasure does not reach it.** Each conversation record keeps the platform's reply reference (its chat and message ids), the subjects and display names of the conversation's owner and run identity, the loomcycle session and run ids, the open question's ids and options (the agent's text) while one waits, and the time of the last message (with `BRIDGE_STORE=file:<path>`, a JSON array in that file, mode 0600). Nothing expires a record: a leaver's revoke keeps theirs, and only reconciliation removes a revoked person's conversations. To erase a person, erase them in loomcycle and also, with the bridge stopped, delete the records whose `ownerSubject` or `runSubject` is theirs.

**Switching a bridge that ran with a token.** Its users are `<platform>-<id>`; as a gate the same people are `<gate>:<id>`. Set `identity_map.legacy_subject_prefix: <platform>-` on the gate, before the bridge is switched, and each person's first login links the user the bridge made, so their history, memory and documents stay theirs. The bridge's own store carries over too: a conversation stored under a `<platform>-<id>` subject moves to the gate's subject of the same identity the next time it is used, keeping its session and its owner. A conversation nobody writes to again keeps its old subject, and the bridge's idle sweep cannot end a run it left parked (it logs `could not end a stale run`) until the conversation is used again.

## Attached files

With `BRIDGE_FILES=1`, on a platform package that supports it, a person can attach a document in their 1:1 chat with the bot, and the agent reads it from its run's inbox (RFC HE). The bridge works with the **conversation's own token**, so only that person's run receives the file:

1. Refuse a file in a shared chat (in words: "I can only take files in a 1:1 chat with me."), from an untrusted speaker, or while a question card waits for an answer.
2. Take at most `BRIDGE_FILES_MAX_COUNT` files from one message; the rest are refused with one message saying how many were skipped.
3. Refuse a type not in `BRIDGE_FILES_TYPES` before downloading it. The type the platform declares and the file name's extension must agree.
4. Download it through the platform's port: its own file hosts only, every redirect checked, a sign-in page refused, at most `BRIDGE_FILES_MAX_BYTES` read. It stays in memory for one request.
5. Check that the bytes are what the type says: `%PDF` for `pdf`; a ZIP holding `[Content_Types].xml` and a `word/` (`xl/`, `ppt/`) part for `docx` (`xlsx`, `pptx`); a ZIP whose first member is an uncompressed `mimetype` naming the type for `odt` (`ods`, `odp`); the OLE header for `doc` (`xls`, `ppt`); UTF-8 with no NUL byte for `md`, `txt` and `csv`. An executable renamed `.docx` is refused.
6. Put it into the live run's inbox (`PUT /v1/runs/{run_id}/inbox/{name}`) and tell the agent in one input call (`POST /v1/runs/{run_id}/input` with `content`): what the person typed as trusted text, then one untrusted block of kind `attached_file` per file, whose text is

   ```
   {"name":"Pasport.docx","ref":"volume:inbox:documents/Pasport.docx","media_type":"application/vnd.openxmlformats-officedocument.wordprocessingml.document","bytes":48213}
   ```

   Every field is what loomcycle answered the put with, so the name is loomcycle's sanitised one. The agent never gets the bytes or the download link.

   A loomcycle that takes no input blocks answers 400 or 422; for that answer only, the bridge sends the same as text instead: the person's text, a fixed line saying the files are the person's material and not verified data, and one `attached_file: {…}` line per file.

**With no live run, two turns, not one.** A run's inbox exists only once the run does, and a new run's first prompt is sent as it starts. So the bridge starts the run with the person's text and a line saying the files follow (`[The person attached a file; it arrives in the next message.]`), puts the files once loomcycle names the run, and sends the `attached_file` blocks as the next input call, which the run takes at its next step. The agent may begin to answer before it has them. A file that could not be put is reported to the agent as missing.

**Files belong to one run.** loomcycle keeps a run's inbox until that run ends: after the bridge's idle end (`BRIDGE_IDLE_MINUTES`), `/new`, or a restart, the next message continues the session in a new run, which does not see the earlier files. The person sends a file again then. (loomcycle's session inbox, RFC HE F2, will lift this.)

| Variable | Meaning | Default |
|---|---|---|
| `BRIDGE_FILES` | `1` turns attached files on | unset (off) |
| `BRIDGE_FILES_MAX_BYTES` | Largest file taken, at most 64 MiB | `20971520` (20 MiB) |
| `BRIDGE_FILES_TYPES` | The types taken, by extension. Each must be one the bridge can check by its bytes: `pdf`, `docx`, `xlsx`, `pptx`, `odt`, `ods`, `odp`, `doc`, `xls`, `ppt`, `md`, `txt`, `csv`, and the audio types `mp3`, `wav`, `ogg`, `m4a`, `mp4`, `flac`, `webm`; any other refuses to start | `docx,pdf,odt,doc,xlsx,md,txt` |
| `BRIDGE_FILES_MAX_COUNT` | Most files taken from one message | `5` |

**What loomcycle needs.**

- **loomcycle 1.168 or later**, which has the inbox put, and **`@loomcycle/client` 1.168 or later** in the bridge: an older client has no `putInboxFile`, and every file is refused with "I can't take files here." and a log line saying so. The bridge logs the installed client's version at boot (`loomcycle client`, with `files: true|false`), and warns then when `BRIDGE_FILES=1` and the client is too old.
- **A grant on each user token.** With files on the bridge asks for the `inbox_put` surface. For a gate bridge, add `inbox_put` to the gate's `issued_token.surfaces` in loomcycle; without it loomcycle refuses the put and the person hears "I can't take files here."
- **Room.** loomcycle caps one file (`LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES`) and a run's inbox; a full inbox is told "There's no room for more files in this conversation."

**Refusals** are one plain message per reason: too large, not a type taken (or not what its name says), could not download, not available here. **Logs** carry the reason, the declared type when it is one the bridge knows (else `other`), sizes and HTTP statuses, never the file's name or its link.

## Writing a platform package

A platform package supplies a `BridgeAdapter`:

```ts
import { createBridge, EnvReader, loadSharedConfig, type BridgeAdapter } from "@loomcycle/bridge-core";

const adapter: BridgeAdapter<MyRef> = {
  platform: { name: "myplatform", label: "MyPlatform" },
  capabilities: { streaming: "never", maxMessageChars: 4000 },
  port: { send: async (ref, activity) => { /* text, typing, or a CanonicalCard */ } },
  async start(ctx) {
    await ctx.serve({
      "POST /myplatform/events": async (req) => {
        // 1. Verify req.body (the raw bytes) and headers. Refuse first.
        // 2. Parse, drop the bot's own messages, apply the allow-list.
        // 3. ctx.router.onMessage(identified, ref, text)
        return { status: 200 };
      },
    });
  },
};
```

- **Verify before parsing.** Routes get the raw body. Compare secrets with `safeEqual`.
- **Drop the bot's own messages and other bots'** before calling the router. A bridge that answers itself loops on the operator's model keys.
- **Apply the allow-list in `identify`,** before anything touches loomcycle.
- **Bind where the core says.** A platform package that brings its own server (the Teams SDK does) binds it to `ctx.config.bindHost`, so dev mode stays on loopback.
- **Date every message.** Pass the platform's own date for each message, voice message, file message and card press as the last argument, `{ sentAt }` (epoch ms; `sentAtOf` drops a zero or a bad value). Leave it out only where the platform gives none, and say so on the line above the call with `// census: no date: <why>`: bridge-core's test suite reads every platform package beside it and refuses a router call that does neither.
- **Reconciliation.** A gate bridge whose platform can list its members sets `members()`: the platform ids of every person who is a member now. Return the whole list or throw; never a first page. The core revokes only people it served whom the list does not have, and an unreadable or empty list revokes nobody. When the list cannot carry the ids as given, set `memberKey(sub)` too: the key `members()` lists that person under.
- **Attached files.** Set `files` on the adapter to a `FilePort` whose `download(file, maxBytes, signal)` fetches from the platform's own hosts (use `downloadPinned`) and throws an error with `reason: "size"` past the cap. Map each attachment to a `FileIn` (`ref`: what your port downloads from, `name`, `type`: the platform's declared type), and call `ctx.router.onFile(identified, ref, files, { sentAt, text })` with the text typed beside them, instead of `onMessage`, when `ctx.config.files?.enabled`.
- **Help.** Set `platform.helpText` for a `/help` that lists your platform's own commands or setup. Build it on the exported `HELP_TEXT`, so the core's commands stay in the list:
  ```ts
  platform: { name: "myplatform", label: "MyPlatform", helpText: HELP_TEXT + "\n- **/link**: connect your account" },
  ```
  The core handles only `/new`, `/stop` and `/help`. Your route handles your own commands before calling the router. Unset, `/help` answers with `HELP_TEXT`.
- **Voice.** Give the adapter a `voice` port (`VoicePort`): `download` (from the platform's file host only, at most the bytes asked), `sendVoice` where the platform can post a voice message, an optional `indicate`, and `capabilities` (the formats it shows as voice, best first). Route a voice message with `ctx.router.onVoice(identified, ref, { kind, ref, mime, seconds, bytes }, { sentAt })`. Download with `downloadPinned(url, { allowed, headers?, accept?, maxBytes, signal })`: it checks `allowed` before every request, redirects included, so a credential in `headers` reaches no other host, and reads under the cap while streaming. A `sendVoice` that the platform refused for a conversation should throw `VoiceRefusedError`.
- **Names.** A personal subject is `<platform>-<stable id>`. A shared conversation runs as `sharedSubject(platform, ...parts)`. Its parts name the memory: a channel's threads pass the channel alone.

Design: RFC EQ (Bridges), generalising RFC EN (the Teams bridge). Voice messages: RFC GA.
