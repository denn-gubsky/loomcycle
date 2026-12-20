# @loomcycle/bridge-slack

A Slack bot for a [loomcycle](https://github.com/denn-gubsky/loomcycle) interactive agent. People chat with the agent in Slack. In a DM each person is their own loomcycle user, with their own runs, memory, history and rate limit, and a token budget of their own when loomcycle holds one for them (the gate's `new_user.budget`, below); a channel or group DM is a loomcycle user of its own.

- **Streamed answers** in DMs, with Slack's native AI streaming. Channels get one message per turn, in the thread.
- **Steering:** a message sent while the agent is working reaches it mid-turn.
- **Questions and reviews** from the agent arrive as Block Kit cards with buttons.
- **Commands:** `/new` (start over), `/stop` (stop the current answer), `/help`, typed as the whole message.
- **Voice messages** (optional): send a clip, hear the answer as an audio file. See [Voice messages](#voice-messages).
- **Restarts lose nothing:** the next message continues the conversation, with the agent's full history.

Built on [`@loomcycle/bridge-core`](../bridge-core). Design: RFC EQ (Bridges) in the loomcycle document store.

## How it works

```
Slack ──HTTPS /slack/events, /slack/actions──▶ bridge-slack ──private network──▶ loomcycle
  ◀──────────── Web API (chat.postMessage, chat.*Stream) ────┘
```

- **Only the bridge is public.** loomcycle stays on your private network.
- **No Slack SDK.** The bridge checks Slack's request signature itself and calls the Web API with `fetch`.
- **Ack first.** Slack wants an answer within three seconds, so the bridge answers at once and works after. A retried event (`X-Slack-Retry-Num`) is recognised by its `event_id` and taken once.
- **Per-user tokens.** The bridge holds a tenant-operator token and uses it only to register each Slack user (`slack-<team id>-<user id>`) and mint them a short-lived token that can start only the configured agent. As a loomcycle gate (below) the bridge holds no token at all.

## Setup

### 1. loomcycle

Run loomcycle with authentication on and a persistent store. Pick the agent the bot runs (for example `chat` from `LOOMCYCLE_PRESETS=base,chat`) and mint the bridge's token, a tenant operator in the tenant your Slack users will live in:

```bash
loomcycle operator-token create --name slack-bridge --tenant acme --subject slack-bridge --scopes substrate:tenant
```

### 2. The Slack app

1. At [api.slack.com/apps](https://api.slack.com/apps), **Create New App → From scratch**, in your workspace.
2. **OAuth & Permissions → Bot Token Scopes:** add `chat:write`, `app_mentions:read` and `im:history`. Add `users:read` too if you want the agent to see people's display names; without it, people are named by their Slack id. For [voice messages](#voice-messages), add `files:read` and `files:write`.
3. **App Home:** turn on the **Messages Tab** and allow users to send messages from it, so people can DM the bot.
4. **Install to Workspace.** Copy the **Bot User OAuth Token** (`xoxb-…`) into `SLACK_BOT_TOKEN`.
5. **Basic Information → App Credentials:** copy the **Signing Secret** into `SLACK_SIGNING_SECRET`.
6. Start the bridge (step 3), reachable over HTTPS. Then:
   - **Event Subscriptions:** enable, set the Request URL to `https://<bridge-host>/slack/events` (Slack verifies it at once), and subscribe to the bot events `message.im` and `app_mention`. Don't subscribe to `message.channels`: mentions arrive as `app_mention`, and the bridge ignores plain channel messages.
   - **Interactivity & Shortcuts:** enable, and set the Request URL to `https://<bridge-host>/slack/actions`.
7. Invite the bot to the channels it should answer in (`/invite @your-bot`).

Your workspace's team id (`T…`) goes in `SLACK_BRIDGE_ALLOWED_TEAMS`. The bridge logs a warning at start if its own workspace is not in the list.

### 3. Run the bridge

```bash
npx @loomcycle/bridge-slack
```

Or run the container image, `denngubsky/loomcycle-bridge-slack` (also `ghcr.io/denn-gubsky/loomcycle-bridge-slack`), tagged with the package version. It takes the same environment variables. Mount a volume at `/data` and set `BRIDGE_STORE=file:/data/slack.json` to keep each conversation's session across restarts:

```bash
docker run --env-file slack-bridge.env -p 3000:3000 -v slack-bridge-data:/data denngubsky/loomcycle-bridge-slack:<version>
```

Configuration is by environment. The shared variables (every bridge reads them):

| Variable | Meaning | Default |
|---|---|---|
| `LOOMCYCLE_BASE_URL` | loomcycle's URL. From `@loomcycle/bridge-core` 0.4.0: `https://`, or `http://` to localhost; over a private network set `BRIDGE_ALLOW_INSECURE_LOOMCYCLE=1` | required |
| `LOOMCYCLE_TOKEN` | The bridge's `substrate:tenant` token | required, unless the bridge is a gate (below) |
| `BRIDGE_AGENT` | The loomcycle agent every conversation runs | required |
| `BRIDGE_TOKEN_TTL_SECONDS` | Lifetime of a user's token | `43200` |
| `BRIDGE_RATE_PER_MINUTE`, `BRIDGE_RATE_BURST` | Runs a user may start per minute, and the burst | `6`, `10` |
| `BRIDGE_USER_ACCESS_MODE` | `isolated` (a user sees only their own data) or `tenant` | `isolated` |
| `BRIDGE_IDLE_MINUTES` | End a conversation's run after this long without a message; the next message continues it | `1440` |
| `BRIDGE_STORE` | `memory`, or `file:<path>` to survive restarts on one instance | `memory` |
| `BRIDGE_DEV` | `1` turns request signature checks off, for local testing only. From `@loomcycle/bridge-core` 0.4.0 it is refused on a gate, and the listener binds loopback only | unset |
| `PORT` | Listen port | `3000` |

Slack's own:

| Variable | Meaning | Default |
|---|---|---|
| `SLACK_BOT_TOKEN` | The Bot User OAuth Token (`xoxb-…`) | required |
| `SLACK_SIGNING_SECRET` | The app's signing secret | required |
| `SLACK_BRIDGE_ALLOWED_TEAMS` | Comma list of workspace (team) ids the bot answers in | required |
| `SLACK_BRIDGE_SHARED_TRUST` | How a channel's or group DM's speakers are marked: `trusted` or `untrusted` | `trusted` |
| `SLACK_BRIDGE_STREAMING` | `1` streams DM answers; `0` sends one message per turn | `1` |
| `SLACK_BRIDGE_API_BASE_URL` | Slack's Web API (https; plain http only to localhost, for a local fake) | `https://slack.com/api` |

## As a loomcycle gate

Since 0.3 the bridge can be a loomcycle gate instead of holding a token: it signs who is talking with its own key, and loomcycle provisions the user and issues the token. A stolen bridge can then only speak for Slack users, never act as a tenant operator. Set `BRIDGE_GATE` and the bridge runs this way; without it, it runs with `LOOMCYCLE_TOKEN` as before.

1. Make a key pair. The private half goes to the bridge only:

   ```bash
   node -e 'const {privateKey,publicKey}=require("node:crypto").generateKeyPairSync("ed25519");
   console.log("BRIDGE_GATE_KEY=" + JSON.stringify(privateKey.export({format:"jwk"})));
   console.log("public_key: " + JSON.stringify(publicKey.export({format:"jwk"})))'
   ```

2. Register the gate in loomcycle, in the tenant the bridge used:

   ```yaml
   auth:
     gates:
       slack:
         kind: external
         public_key: { kty: OKP, crv: Ed25519, x: "<the public x>" }
         issued_token: { ttl: 12h, agents: [chat], overrides: [interactive], rate: { per_minute: 6, burst: 10 } }
         identity_map:
           tenant: acme
           provision: auto
           legacy_subject_prefix: slack-
           new_user: { budget: { soft_limit: 500000, hard_limit: 1000000 } }   # tokens a month, per user
   ```

   `issued_token` is required, or the gate does not load (write `issued_token: unrestricted` for tokens with the user's whole member reach). `new_user.budget` becomes each new user's token limit, so people the bot admits are capped without a limit written for each; leave it out and they have none.

   `legacy_subject_prefix: slack-` keeps the people the bridge already served: each person's first message through the gate links the user the bridge made (`slack-t0123abcd-u0456efgh`, a channel's `slack-conv-<hash>`), so their history, memory and documents stay theirs. Without it they would start again as new users `slack:t0123abcd:u0456efgh`. New people are `slack:<team>:<user>` either way, lower-cased.

3. Reconfigure the bridge: set `BRIDGE_GATE=slack`, `BRIDGE_GATE_AUDIENCE` (loomcycle's `LOOMCYCLE_PUBLIC_URL`) and `BRIDGE_GATE_KEY`, and remove `LOOMCYCLE_TOKEN` and `BRIDGE_USER_ACCESS_MODE`, which a gate bridge refuses. Then retire the old operator token. The other `BRIDGE_GATE_*` settings are in `@loomcycle/bridge-core`'s README.

Do it in this order: the gate, with its prefix, must be in loomcycle before the bridge switches, or the first messages would make new, empty users.

As a gate the bridge also tells loomcycle about groups and leavers, which it takes `trusted: true` on the gate and an `identity_map.groups` block to use. The groups, which an operator maps (`group_map`) and binds permissions to, are:

- a channel's or group DM's own user: `slack-team-<team>` and `slack-channel-<team>-<channel>`;
- a person: `slack-team-<team>`, plus `slack-team-<team>-admins` when Slack says they are an admin or owner of that workspace. A guest account (single- or multi-channel, or from another organisation) is in `slack-team-<team>-guests` only. Reading this takes the `users:read` scope; without it, or for a deleted account or a bot, the bridge asserts no groups, and loomcycle changes none.

A person deactivated in an allowed workspace is revoked in loomcycle: disabled at once, then removed by the gate's removal policy. For that, subscribe to the `user_change` event and grant `users:read`. The bridge revokes before it answers Slack; if loomcycle does not take it, Slack is answered with an error and delivers the event again.

From `@loomcycle/bridge-core` 0.4.0, a revoke loomcycle does not take is also kept and retried by the bridge itself, so a loomcycle outage longer than Slack's redelivery no longer loses it. The bridge also reconciles a few minutes after start and every `BRIDGE_GATE_SYNC_HOURS` (default 6): it reads each allowed workspace's people with `users.list` (the same `users:read` scope) and revokes each person it served 1:1 whom Slack no longer lists, so a person who left while nothing was listening is removed too. People are matched by user id, not by workspace and user id: under Enterprise Grid one person is in several workspaces, and the workspace a message names them by need not be the one `users.list` reports. It never removes anyone for being missing from the bridge's own store, and a round that would revoke more than `BRIDGE_RECONCILE_MAX_REVOKES` revokes nobody. Use `BRIDGE_STORE=file:<path>`: a memory store starts empty after a restart. `@loomcycle/bridge-core`'s README has the details.

## Voice messages

With `BRIDGE_VOICE=1` a person can send the bot a Slack clip, or share an audio file, instead of typing (RFC GA). The bridge downloads it, has loomcycle transcribe it with the conversation's own token, and gives the agent the text, marked `(voice message)`. When the reply should be spoken (by default: when the question was), loomcycle voices it and the bridge posts it as an audio file. The text reply is always sent as well. The shared settings (`BRIDGE_VOICE_*`, `/voice on|off|auto`) are described in [`@loomcycle/bridge-core`](../bridge-core#voice-messages).

- **What is taken:** a DM, or a message that mentions the bot in a channel, carrying exactly one audio file: a clip recorded in Slack, or a shared file whose type is audio. As with text, a channel message must mention the bot; a clip there without `@your-bot` is ignored. Text typed beside the clip is not read. Video clips, images, and several files at once are not taken.
- **Replies are an audio file in the thread,** titled with the label (`AI voice` by default), not a native Slack clip: no API posts a clip. It goes beside the text reply: in the thread a channel conversation runs in, and in a DM in the thread of the answered message when DM replies stream, else top-level.
- **Scopes:** `files:read` (to download the clip) and `files:write` (to upload the reply). Both are new for this bridge, so an existing install must add them and be reinstalled. `files:read` lets the bot read the files shared in conversations it is in. At start, with voice on, the bridge logs a warning when Slack reports either scope missing; it starts anyway, and text keeps working.
- **Downloads** carry the bot token only to `https://files.slack.com`, checked before every request and on every redirect. A response that is not audio, video or `application/octet-stream` (Slack answers a request it does not accept with its HTML sign-in page) is refused; octet-stream bytes are typed by the clip's own mimetype, and the download stops as soon as it passes `BRIDGE_VOICE_MAX_BYTES`. The upload sends the bytes to the pre-signed URL Slack returns, without the token. Nothing is written to disk.
- **When Slack refuses the upload** (`not_in_channel`, `channel_not_found`, `missing_scope`), spoken replies stop in that conversation until someone sends `/voice on`. The text reply has already gone out.

**What loomcycle needs:**

- the `speech:` and `transcription.stt:` engines. Slack's inline player is offered `mp3` first, then `ogg`, then `wav`; loomcycle returns `wav`, plus the one format set by `speech.format` when `speech.encode` is configured. Set `speech.encode` with `speech.format: mp3` for the most reliable inline playback. With `wav` only, replies are still uploaded as `wav` files.
- a grant on each user token: loomcycle 1.141 or later. For a gate bridge, add `surfaces: [speech, transcription]` to the gate's `issued_token` in loomcycle; without it the bridge stays on text.
- **Rate:** a voice turn takes three starts from the user's rate (transcribe, run, speak). Raise `BRIDGE_RATE_PER_MINUTE` to at least `12` with voice on.

**Not yet confirmed against a real workspace** (RFC GA P0): the clip's exact fields (file `subtype` `slack_audio`, its `mimetype`, whether `duration_ms` comes with it, whether the event carries `url_private_download` or only a file id), which content type the download is served with, and which of `mp3`, `ogg` and `wav` Slack plays inline. A clip whose event carries no download link is answered with "I couldn't download that voice message." Slack's own clip transcripts are not used.

## Conversations

- **A DM** is one conversation, one loomcycle user: the person.
- **A channel thread** is one conversation. Mention the bot (`@your-bot …`) to start or continue one; it answers in the thread. All threads of a channel share one loomcycle user (`slack-conv-<hash>`), so the channel's memory spans its threads while each thread is its own run. A group DM works the same way.
- In a shared conversation the agent sees each message labelled with the speaker's name. The person who started it answers the agent's cards, and only they can `/new` or `/stop`.
- **Streaming.** Slack streams a message only as a thread reply, so a streamed DM answer appears in the thread of the message it answers. If Slack refuses to start a stream (the workspace or the app's settings may not allow it), the bridge logs Slack's error code and sends the turn as ordinary messages. If Slack reports that a person stopped a streamed answer (`stopped_by_user`), the agent's turn is stopped too.
- **Cards.** A question with options lists them all numbered (up to 20) and shows a button for each of the first six, then Decline; reply with a number or an option's text to answer, or with your own words when the question allows them. With `BRIDGE_STORE=file:<path>` an open question still answers after a restart. See [Questions](../bridge-core#questions). A free-text question asks for a reply in the conversation, which the bridge takes as the answer. A review shows Approve and Send back. A used card is replaced by its result.
- **Recommended options.** When the agent recommends options, the list says "(recommended)" or "(acceptable)" beside them, and a recommended one's button is highlighted.
- **Typing.** Slack has no typing indicator for a bot outside its assistant threads, so none is shown.

## Trust

- **DMs are trusted:** the person's text is part of the agent's prompt.
- **Channels and group DMs** are trusted by default, as the speakers are members of an allow-listed workspace. Set `SLACK_BRIDGE_SHARED_TRUST=untrusted` to send what they write as an untrusted block: the agent reads it as data, and it never reaches memory. An untrusted speaker may press a card's buttons but not type an answer.

## Security

- **Inbound:** every request's `X-Slack-Signature` is checked against the raw body before anything is parsed, compared in constant time, and refused when its timestamp is more than five minutes off. `url_verification` is answered only after the check.
- **Workspace fence:** the workspace a request is delivered for must be in `SLACK_BRIDGE_ALLOWED_TEAMS`. A refused conversation is told once and never reaches loomcycle.
- **Slack Connect guests:** a speaker whose own team is not allowed is a guest. In a shared channel or group DM a guest is admitted as **untrusted**, whatever `SLACK_BRIDGE_SHARED_TRUST` says: the run stays the conversation's, and the guest's text is data. A guest never owns a thread: in one a guest opened, the first member who speaks or presses a button there answers its cards and may `/stop` it. A guest's DM is refused, since there they would run as themselves. A speaker's own team is the event's `user_team`, else its `team`. An event that carries neither is taken as a member of the workspace it was delivered for (the envelope's `team_id`), unless the envelope says `is_ext_shared_channel: true` (absent counts as false): then the speaker's team is unknown, which counts as a guest's and goes further. Such a message is refused everywhere, with the notice in a DM and silently in a channel, because the only subject it could have is a member's, and that would let it act as the member. A button press counts the same way with no `user.team_id`, in any channel.
- **No loops:** every bot's messages and the bot's own (learned with `auth.test`) are dropped before anything else, including a shared file, so the bridge's own audio reply is never taken as a voice message. Edits, joins and other subtyped events are dropped too; with voice on, `file_share` passes only when it carries one audio file.
- **Outbound text is inert.** Nothing the agent writes can page a channel or disguise a link: every `<`, `&` and `]` it writes outside a code block is broken with an invisible word joiner, so no mention (`<!channel>`, `<!here>`, `<@U…>`), Slack link (`<url|label>`), Markdown link, image or entity can form, and a link shows its real target as text. A bare `@here`, `@channel` or `@everyone` is broken the same way. Inside a ```` ``` ```` code block, code stays copyable and only what could still form a link or mention is broken. Fields Slack reads as mrkdwn (a card's notification text, a private reply) are escaped instead.
- **No unfurls:** every message is posted with `unfurl_links` and `unfurl_media` off, so a link the agent writes is never fetched by Slack. Streamed messages are not unfurled by Slack. The bridge never builds an image or attachment from a URL.
- **Least privilege:** the bridge's own token never runs agents. A user's token is limited to one agent, its per-run overrides are locked except `interactive`, it is rate-limited, and it expires. A card's result goes only to Slack's own `response_url`, never with the bot token.
- **Nothing at rest:** tokens are kept in memory. Logs carry ids and Slack error codes, never tokens, signatures, message text or agent output.

## Limits

- A message is at most 10,000 characters; a longer answer is split. Slack takes 12,000 in `markdown_text`, and the margin covers its counting, the word joiners and the bridge's notices.
- A streamed answer is appended at most about once a second (`chat.appendStream` allows over 100 a minute), and continues in a new message past 10,000 characters.
- One bot token serves one workspace. To serve several, run one bridge per workspace.
- With `BRIDGE_STORE=memory` a restart forgets which loomcycle session each conversation was in; use `file:<path>` (one instance) or your own `ConversationStore` (several).
- A rate-limited Slack call is retried after Slack's `Retry-After`, up to three times and 30 seconds a wait.

## As a library

```ts
import { createSlackBridge, loadConfig } from "@loomcycle/bridge-slack";

const bridge = createSlackBridge(loadConfig(), { store: myRedisStore });
await bridge.start();
```

`createSlackAdapter(config).routes(...)` gives the two routes for a server of your own.

## Development

```bash
npm ci
npm run typecheck
npm test                          # unit and end-to-end tests, with fake Slack and loomcycle
./test/integration/run.sh         # builds loomcycle from this repo (Go required), boots it on the mock
                                  # provider, and drives the built bridge with signed Slack requests
```
