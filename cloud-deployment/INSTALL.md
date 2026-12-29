# loomcycle cloud deployment — install runbook

Target: **Ubuntu 25.04** (`cloud-home.local`), deploy directory
`/home/denn/work/loomcycle-cloud/`. Everything runs in one Docker Compose stack;
loomcycle is exposed at `app.loomcycle.cloud` and the landing page at
`loomcycle.cloud`, both through a Cloudflare tunnel (no open host ports).

---

## Phase 0 — Host prerequisites

```bash
# Docker Engine + the compose plugin
sudo apt-get update && sudo apt-get install -y docker.io docker-compose-v2 make
sudo usermod -aG docker "$USER"     # log out/in so `docker` works without sudo
ls /dev/net/tun                      # must exist (kernel-mode tailscale needs it)
```

You also need, ahead of time:
- A **Tailscale** account with the local Ollama box already on the tailnet.
- A **Cloudflare** account with the `loomcycle.cloud` zone.
- At least one **LLM provider API key** (Anthropic/OpenAI/…), unless you route only
  to the local Ollama.

---

## Phase 1 — Copy the deploy directory to the host (rsync over SSH)

Run these from your **workstation** (where this repo is checked out) — nothing here
needs the repo present on the host. Set the target once:

```bash
HOST=denn@cloud-home.local            # your hosting PC (SSH access required)
DEPLOY=/home/denn/work/loomcycle-cloud
```

rsync `cloud-deployment/` to the host. The excludes keep local build + secret
artifacts off the wire: the landing image builds **on the host**, and the real
`.env.*` files are created on the host in Phase 5 (never shipped from your
workstation). There is **no `--delete`**, so a re-sync updates the config/app
files without ever touching the host's runtime data (`pgdata/`, `data/`, …) or its
env files:

```bash
rsync -avz \
  --exclude 'landing/node_modules' \
  --exclude '.env.secure' --exclude '.env.insecure' \
  cloud-deployment/ "$HOST:$DEPLOY/"
```

Then, on the host, create the runtime sub-directories + set ownership (`-t` gives
`sudo` a TTY for its prompt):

```bash
ssh -t "$HOST" "cd '$DEPLOY' && \
  mkdir -p data config work dynamic pgdata ts-state searxng web retention-exports pinchtab-data && \
  sudo chown -R 65532:65532 data work dynamic retention-exports && \
  sudo chown -R 1000:1000 pinchtab-data"
```

`config/loomcycle.yaml` (SearXNG wiring), `searxng/settings.yml`, the `landing/`
Node app, and `postgres/initdb.d/00-init.sql` ride along in the sync — leave them
in place. The landing image builds on `make up` (`build: ./landing`). Re-run the
rsync anytime to push config/app changes; it never deletes the host's data or env.

---

## Phase 2 — Landing page

rsync the drafted static site into the host's `web/` (the Node landing serves it;
the `functions/` dir is unused because the landing reproduces `/api/*` + the `/v1`
inner-link proxy server-side). This also ships the hero/mascot videos, which are
**not in git** — they live on your workstation and reach the host via this sync:

```bash
# reuses $HOST / $DEPLOY from Phase 1
rsync -avz cloud-web/ "$HOST:$DEPLOY/web/"
```

---

## Phase 3 — Tailscale auth key

Tailscale **admin console → Settings → Keys → Generate auth key**: make it
**reusable** and (recommended) **tagged** (e.g. `tag:cloud`). Copy the
`tskey-auth-…` value into `TS_AUTHKEY` in `.env.secure` (Phase 5).

Find the local Ollama's tailnet IP after the stack is up (`make` step) — or from
any tailnet device: `tailscale status | grep -i ollama-host`. You'll put it in
`OLLAMA_BASE_URL` as a **raw IP** (`http://<tailnet ip>:11434`).

---

## Phase 4 — Cloudflare tunnel + DNS

1. **Zero Trust → Networks → Tunnels → Create a tunnel** (type *Cloudflared*).
   Copy the **tunnel token** (`eyJ…`) → `CLOUDFLARE_TUNNEL_TOKEN` in `.env.secure`.
2. Add **two Public Hostnames** on that tunnel:

   | Hostname | Service |
   |---|---|
   | `app.loomcycle.cloud` | `http://loomcycle-edge:8787` |
   | `loomcycle.cloud`     | `http://landing:8080` |

   > ⚠️ **The app hostname points at `loomcycle-edge:8787`, NOT `loomcycle:8787`.**
   > loomcycle shares the tailscale netns and has no DNS name of its own;
   > `loomcycle-edge` is the tailscale container's alias on the compose `edge`
   > network, which only cloudflared shares. Going through it is what lets
   > loomcycle trust `CF-Connecting-IP` from cloudflared alone. Older installs
   > used `http://tailscale:8787`: that still works, but every sign-in then
   > counts against one shared throttle bucket.

3. Cloudflare auto-creates the proxied DNS records for the tunnel.

4. **Cloudflare Access — gate `/api` (required: the website's sign-in and signup).** In shared-tenant mode the Access policy decides who may request access at all.
   Zero Trust → **Access → Applications → Add → Self-hosted**:
   - Application domain: `loomcycle.cloud`, **Path: `api`** (protects `/api/*` — the
     marketing page at `/` stays public).
   - Identity: add **Google** as the login method; add an Access **policy** (e.g.
     Allow — emails ending in your domain, or a specific allow-list).
   - After creating it, open the app's **Overview → Application Audience (AUD) Tag**
     and copy it → `CF_ACCESS_AUD` in `.env.insecure`. Set `CF_ACCESS_TEAM_DOMAIN`
     to your team hostname (e.g. `yourteam.cloudflareaccess.com`).
   - (Optional, recommended: a second Access app over `app.loomcycle.cloud` for
     defense-in-depth on the runtime UI.)

---

## Phase 5 — Env files

Phases 5–7 run **on the host** (Phases 3–4 were dashboard steps). SSH in first:

```bash
ssh "$HOST"                          # open a shell on the hosting PC, then:
cd /home/denn/work/loomcycle-cloud   # the $DEPLOY path, on the host
```

```bash
cp .env.insecure.example .env.insecure
chmod 600 .env.secure   # after you create it below
```

Edit **`.env.insecure`** (non-secret):
- `OLLAMA_BASE_URL` → the Ollama tailnet **IP** (Phase 3).
- `CF_ACCESS_TEAM_DOMAIN` + `CF_ACCESS_AUD` → from the Access app (Phase 4).
- `LOOMCYCLE_PUBLIC_URL=https://app.loomcycle.cloud` + `LANDING_ORIGIN=https://loomcycle.cloud`.
- Adjust presets to taste. Retention, the Ollama context size and GPU offload
  are in `config/loomcycle.yaml`, not here.

Create **`.env.secure`** (there is no committed template — repo policy forbids a
`.env.secure*` file in git). Fill every `REPLACE_ME`, then `chmod 600 .env.secure`:

```bash
# ── loomcycle core ──
LOOMCYCLE_AUTH_TOKEN=REPLACE_ME              # openssl rand -hex 32
# LOOMCYCLE_OPERATOR_TOKEN_PEPPER is legacy: don't set it on a new install (the pepper derives from LOOMCYCLE_SECRET_KEY).
# An existing install keeps it until the boot log reports no token row left under it — docs/CONFIGURATION.md, Token pepper.
# LOOMCYCLE_ADMIN_TOKEN=SAME_AS_AUTH_TOKEN   # per-person mode only (LANDING_TENANT empty): the landing mints with it
LOOMCYCLE_AUTH_MANAGE_TOKEN=REPLACE_ME       # the landing's auth:manage token — see "Enabling accounts" below
LOOMCYCLE_SECRET_KEY=REPLACE_ME              # required (password gate, audit chain, credentials); openssl rand -base64 32
# LOOMCYCLE_SECRET_KEY_PREVIOUS=             # only while changing the key: the old one. Remove it when `loomcycle secrets status`
#                                            # says so — docs/CREDENTIALS.md, "Changing the secret key"
LOOMCYCLE_WORKER_TOKEN=REPLACE_ME            # required (the conversion workers' token); openssl rand -hex 32
# ── Postgres (this password MUST equal the one in the two DSNs) ──
POSTGRES_PASSWORD=REPLACE_ME_STRONG
LOOMCYCLE_PG_DSN=postgres://loomcycle:REPLACE_ME_STRONG@postgres:5432/loomcycle?sslmode=disable
LOOMCYCLE_SQLMEM_PG_DSN=postgres://loomcycle:REPLACE_ME_STRONG@postgres:5432/loomcycle_sqlmem?sslmode=disable
# ── sidecars ──
# WORKSPACE_WORKER_TOKEN=                    # after Phase 7: the workspace worker's minted token ("Workspace worker")
TS_AUTHKEY=tskey-auth-REPLACE_ME             # Phase 3 (reusable, tagged)
CLOUDFLARE_TUNNEL_TOKEN=REPLACE_ME           # Phase 4
SEARXNG_SECRET=REPLACE_ME                    # openssl rand -hex 32
PINCHTAB_TOKEN=REPLACE_ME                    # openssl rand -hex 32 (dev/exec headless browser)
# ── provider keys — at least one your tiers route to ──
ANTHROPIC_API_KEY=
OPENAI_API_KEY=
GEMINI_API_KEY=
DEEPSEEK_API_KEY=
OLLAMA_API_KEY=                              # optional: hosted Ollama cloud (the cloud-kimi alias)
BRAVE_API_KEY=                               # optional paid search fallback
```

Notes:
- **`LOOMCYCLE_ADMIN_TOKEN`** is needed only if you run the landing in per-person
  mode (`LANDING_TENANT=` empty), where it mints tokens. The default shared-tenant
  mode never mints, so leave it out and the landing holds no admin credential.
  When you do set it, it is `LOOMCYCLE_AUTH_TOKEN` (the super-admin bearer). Do
  NOT mint a dedicated `substrate:admin` token for it — that disables the
  `LOOMCYCLE_AUTH_TOKEN` login (no-lockout gate).
- The DSN host is **`postgres`** (the compose service) — don't change it.
- **Headless browser (dev/exec):** the `pinchtab` sidecar gives the deterministic
  `dev/exec` agent `mcp__browser__*` tools (driven via the envelope's optional
  `browser` steps). PinchTab's MCP is stdio-only, so the runtime uses the published
  `denngubsky/loomcycle-browser` image, which carries the pinchtab MCP client
  binary. ffmpeg and poppler run in the `conversion-worker` containers
  (`denngubsky/loomcycle-worker`, RFC GO), which do every file conversion. Nothing is built locally for the runtime any more. The sidecar is internal-only (no published port), and PinchTab keeps
  browsing **local-only** until you widen its domain allowlist (IDPI) — to test
  external sites or your own deployment, follow the pinchtab security guide.
- **Agents' commands:** they run in workspaces on the `workspace-worker` service
  (compose profile `workspace`), which you turn on after the first bring-up — see
  "Workspace worker" below. An agent looks at a page its own workspace serves with
  `Workspace op=screenshot` (the session image carries Chromium); PinchTab is for
  browsing the web.
- **PinchTab allowlist — persistence & declarative option:** `pinchtab config set`
  writes to `/data/.config/pinchtab/config.json`, which is the `./pinchtab-data`
  bind mount, so **the allowlist already survives restarts and reboots** (the "restart
  to apply" only reloads the running server). To manage it declaratively instead —
  version-controlled, no manual `config set` on a fresh volume — copy
  `pinchtab-config.json.example` to `pinchtab-config.json`, then uncomment
  `PINCHTAB_CONFIG` + the read-only config mount in the `pinchtab` service. There is
  **no env var for `allowedDomains`** (pinchtab exposes only `PINCHTAB_CONFIG`,
  `PINCHTAB_TOKEN`, `PINCHTAB_RATE_LIMIT_MAX`); the token stays in the env var while
  the mounted file carries only the non-secret allowlist.

---

## Phase 6 — Bring it up

```bash
make config      # render + validate the merged compose (no secrets printed as values)
make up
make ps          # all services `running`/`healthy`; loomcycle-migrate `exited (0)`
```

`make` wraps `docker compose --env-file .env.insecure --env-file .env.secure …`.

---

## Phase 7 — Verify

1. **Migrate**: `make logs S=loomcycle-migrate` → runs and exits 0.
2. **Runtime**: `make logs S=loomcycle` → `listening on 0.0.0.0:8787`, presets
   layered, **no** `permission denied to create role` and **no** pgvector refusal.
3. **Tailnet**: `docker compose exec tailscale tailscale status` → connected;
   `docker compose exec tailscale wget -qO- http://100.x.x.x:11434/api/tags` → Ollama models.
4. **In-network**: `docker compose exec landing wget -qO- http://localhost:8080/_up` → `{"ok":true}`;
   the landing's inner-link proxy: `docker compose exec landing wget -qO- http://localhost:8080/v1/config` → the public config;
   SearXNG: `docker compose exec searxng wget -qO- http://localhost:8080/healthz` → ok.
5. **Public**: `curl -s https://app.loomcycle.cloud/healthz`; `curl -s https://loomcycle.cloud/healthz`
   and `https://loomcycle.cloud/v1/config` (the landing's inner-link proxy → live status strip
   on the page). Then browse `https://app.loomcycle.cloud/ui` and sign in with `LOOMCYCLE_AUTH_TOKEN`.
6. **Request-access flow** (the self-serve path, shared-tenant mode): open
   `https://loomcycle.cloud`, click **Sign in with Google** → Cloudflare Access →
   Google → back to the landing signed in; **Request access** → the app's invite page →
   choose a password → back on `loomcycle.cloud/?welcome=1`. Signing in now shows the
   awaiting-approval page until a `loomcycle-dev` operator approves the new user in the
   app's **Users** console. (A `curl` to `/api/signup` WITHOUT an Access cookie must
   return `401`; `/api/mint` and `/api/team` return `404` in this mode.)
   In per-person mode (`LANDING_TENANT=` empty) the old flow applies instead: **Create
   token** mints a `substrate:tenant` token for the derived `t_…` tenant.
7. **Functional**: run a `chat/medium` agent that uses WebSearch (proves SearXNG),
   a `dev/exec` run once the workspace worker is on (proves the worker and its
   container engine — e.g. `{"commands":["uname -a"]}`), and a Document op (proves
   SQL Memory + pgvector).

---

## Enabling accounts (password gate; optional until phase 5)

### Shared tenant (the default since 2026-10-31)

Everyone who signs up on the website joins one tenant, `loomcycle-dev`
(`LANDING_TENANT`, set by compose). A visitor who passed Cloudflare Access gets an
invite into it with their e-mail as the login, chooses a password on the app, and
then waits as a **pending** user until an operator approves them. Two things decide
who gets in: the Access policy (who may ask at all) and the operator's approval
(who may use the workspace). There is no website team console and no token vault
in this mode; operators manage people in the app's **Users** console, and API
tokens are made in the app (`/ui` → Tokens).

1. **Runtime** — v1.130.0 or later, which has the password gate's
   pending-approval change (`new_user.status: pending` on a password gate).
   Deploy that runtime **with or before** this repo's `config/loomcycle.yaml`:
   an older runtime ignores the `status` key without a word and would admit
   every sign-up unapproved. The landing guards this too: shared-mode signup
   answers `503 approval_unavailable` while the runtime's `/healthz` version is
   below `LANDING_MIN_RUNTIME_VERSION` (compose default `1.130.0`; set it in
   `.env.insecure` if the release number differs).
2. **The landing's `auth:manage` token** — mint it as in step 2 below and put it in
   `.env.secure` as `LOOMCYCLE_AUTH_MANAGE_TOKEN`. Without it **Request access**
   answers "Accounts are not enabled".
3. **Drop `LOOMCYCLE_ADMIN_TOKEN` from `.env.secure`** (or leave it; shared mode
   never reads it). The landing then holds only the `auth:manage` token.
4. **Existing `loomcycle-dev` users** keep their subjects. Give each a password from
   the app (an operator's own invite or reset), not through the website: if one of
   them presses **Request access** while their subject is their e-mail, the landing
   answers "This address already has an account here" instead of making a
   duplicate account.
5. `make up`, then the manual pass in Phase 7 step 6 above.

Limits in this mode (landing memory): 10 sign-ups an hour per source address and
per e-mail, 3 a day per e-mail, 20 new invites a day for the whole tenant (an
invite that only replaces the visitor's own earlier one is not counted), and 50
live website invites at a time.

To go back to per-person tenants, set `LANDING_TENANT=` (empty) in
`.env.insecure`, put `LOOMCYCLE_ADMIN_TOKEN` back, and set the gate's
`manager_may_recover_owners: true` again (the owner signup attaches a password to
the owner, which needs it). The rest of this section describes that mode.

### Per-person tenants (`LANDING_TENANT` empty)

The landing can move sign-in from minted tokens to loomcycle's password gate
([`AUTH-INTEGRATION.md`](AUTH-INTEGRATION.md)): **Create your workspace** sends a
visitor to `app.loomcycle.cloud/ui/invite#…` to choose a password, and the owner
gets a **Team** view to invite, reset, disable and remove people. It stays off —
the site shows the token vault exactly as before — until
`LOOMCYCLE_AUTH_MANAGE_TOKEN` is set. Turn it on only after the runtime has the
password gate (plan **phase 0 + 1**):

1. **Runtime** — a loomcycle release with RFC FA P0 + P2, and the phase-1 config
   in `config/loomcycle.yaml`: a `kind: password` gate named as `LANDING_AUTH_GATE`
   (default `cloud`), `manager_may_recover_owners: true` (owner "Reset my
   password" and the legacy-owner migration need it), and
   **`allowed_return_to` listing `LANDING_SIGNUP_RETURN_TO` verbatim** — the match is
   exact, query string included (default `https://loomcycle.cloud/?welcome=1`).
   `LOOMCYCLE_PUBLIC_URL=https://app.loomcycle.cloud` is already set and must
   equal `LANDING_APP_URL`; the landing refuses an invite link that points
   anywhere else.
2. **Mint the landing's token** with the admin bearer (it must be minted alone;
   `tenant_id`/`subject` are required but mean nothing for this scope):

   ```bash
   curl -s -X POST https://app.loomcycle.cloud/v1/_operatortokendef \
     -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" -H 'Content-Type: application/json' \
     -d '{"op":"create","name":"cloud-landing","tenant_id":"ops","subject":"cloud-landing","scopes":["auth:manage"]}'
   ```

   Put the returned `token` into `.env.secure` as `LOOMCYCLE_AUTH_MANAGE_TOKEN=…`
   (by hand; don't paste it anywhere else). Keep `LOOMCYCLE_ADMIN_TOKEN` for now —
   `/api/mint` stays until phase 5.
3. **Non-secret settings** in `.env.insecure` (defaults shown in
   `.env.insecure.example`): `LANDING_AUTH_GATE`, `LANDING_APP_URL`,
   `LANDING_SIGNUP_RETURN_TO`. Compose passes them to the landing as `AUTH_GATE`,
   `APP_URL` and `SIGNUP_RETURN_TO`; the prefix keeps them apart from the
   runtime, which loads the same `.env.insecure`.
4. `make up` (recreates `landing`), then check:
   `curl -s https://loomcycle.cloud/api/whoami` with your Access session reports
   `"auth_gate":true`; without a session it is `401`. Then the manual pass: a fresh
   Google account → **Create your workspace** → choose a password → back on
   `loomcycle.cloud/?welcome=1` → **Manage team** → invite, redeem in a private
   window, reset, disable.

To test before deploying, run the landing suite and its smoke against a local
runtime: `cd landing && npm ci && npm test`, then
`SMOKE_RUNTIME_URL=http://127.0.0.1:8787 SMOKE_MANAGE_TOKEN=… node smoke.mjs`
(the runtime's `LOOMCYCLE_PUBLIC_URL` must be that same URL).

To turn accounts off again, remove the token from `.env.secure` and `make up`.

---

## Telegram bridge (optional)

The `telegram-bridge` service is a Telegram bot for one loomcycle agent
(`denngubsky/loomcycle-bridge-telegram`, the `@loomcycle/bridge-telegram`
package). Each person who messages the bot is their own loomcycle user in one
tenant; a group is a user of its own. Telegram posts each message to the bridge
through the tunnel; the bridge talks to the runtime inside `loomnet`. The bridge
is loomcycle's `telegram` gate (`config/loomcycle.yaml`, `auth.gates.telegram`):
it signs who is writing with its own key and holds no loomcycle token, and
loomcycle provisions each person in the tenant `telegram-dev` and issues them a
short-lived token that can only start the bridge's agent. The full
behaviour (groups, trust, buttons, limits) is in
[`packages/bridge-telegram/README.md`](../packages/bridge-telegram/README.md).

It is **off by default** (a compose profile), so a release deploy never starts
it half-configured.

1. **The bot.** In Telegram, open @BotFather, send `/newbot` and keep the token
   it gives you. Leave privacy mode on and do not make the bot a group admin.
   Optionally `/setcommands` with `new`, `stop` and `help`.
2. **Your Telegram id.** Message @userinfobot (or any id bot) for your numeric
   user id, for the allow-list. A refused chat is also logged by the bridge as
   `tg:<chat id>`.
3. **The gate key.** Make an Ed25519 key pair on any machine with Node:

   ```bash
   node -e 'const {privateKey,publicKey}=require("node:crypto").generateKeyPairSync("ed25519");
   console.log("TELEGRAM_BRIDGE_GATE_KEY=\x27" + JSON.stringify(privateKey.export({format:"jwk"})) + "\x27");
   console.log("LOOMCYCLE_TELEGRAM_GATE_PUBLIC_X=" + publicKey.export({format:"jwk"}).x)'
   ```

   The first line (the private key, in single quotes so the env file keeps the
   JSON as it is) goes into `.env.secure` (step 5); the second (the public half,
   not a secret) into `.env.insecure`. The config pins the public half, so the
   runtime needs `LOOMCYCLE_TELEGRAM_GATE_PUBLIC_X` **whether or not the bridge
   runs**: without it the compose file refuses to start. The gate's other
   settings are in `config/loomcycle.yaml`: tenant `telegram-dev`, new people
   held **pending** until an operator approves them in **Users** (focus the
   `telegram-dev` tenant), each with a monthly token budget, and tokens limited
   to `chat/medium`, interactive, 6 runs a minute. Make sure that tenant's user
   tier reaches a provider this stack runs (here the local Ollama).
4. **Tunnel route.** On the tunnel from Phase 4, add a Public Hostname:

   | Hostname | Path | Service |
   |---|---|---|
   | `telegram.loomcycle.cloud` | `^/telegram/webhook$` | `http://telegram-bridge:8443` |

   Do **not** put Cloudflare Access on it: Telegram cannot sign in, and every
   call is authenticated by the webhook secret instead (a wrong one gets `401`).
   If Bot Fight Mode or a WAF rule challenges Telegram's calls, add a skip rule
   for Telegram's webhook ranges `149.154.160.0/20` and `91.108.4.0/22`.
5. **Secrets** — append to `.env.secure`:

   ```bash
   TELEGRAM_BOT_TOKEN=REPLACE_ME                 # from @BotFather
   TELEGRAM_BRIDGE_WEBHOOK_SECRET=REPLACE_ME     # openssl rand -hex 32
   TELEGRAM_BRIDGE_GATE_KEY='REPLACE_ME'         # the private JWK from step 3, in single quotes
   ```

6. **Settings** — in `.env.insecure` (see the Telegram block of
   `.env.insecure.example`): `COMPOSE_PROFILES=telegram`,
   `LOOMCYCLE_TELEGRAM_GATE_PUBLIC_X` (step 3),
   `TELEGRAM_BRIDGE_ALLOWED_USERS=<your id>`, and `TELEGRAM_BRIDGE_AGENT` if not
   `chat/medium` (then change the gate's `issued_token.agents` to match). The
   image version is `BRIDGE_TELEGRAM_VERSION` (default in the compose file);
   release deploys do not change it.
7. **Start and verify.**

   ```bash
   make up                       # or: docker compose … up -d telegram-bridge
   make logs S=telegram-bridge   # expect "telegram webhook set" then "telegram-bridge listening"
   ```

   The bridge calls Telegram's `setWebhook` at every start with
   `TELEGRAM_BRIDGE_PUBLIC_URL/telegram/webhook` and the secret. Then message the
   bot in Telegram: the reply streams in as the agent writes it.

The bridge keeps which loomcycle session each chat is in under the
`telegram-bridge-data` volume, so a restart continues every conversation.

### Voice messages

With `TELEGRAM_BRIDGE_VOICE=1` a person can send the bot a voice note and hear
the reply as one (RFC GA; `docs/SPEECH.md` → "Through a chat bridge"). In this
order:

1. **The speech surfaces on the gate.** `config/loomcycle.yaml` already grants
   `surfaces: [speech, transcription]` on `auth.gates.telegram.issued_token`, at
   `rate: { per_minute: 12, burst: 20 }`. Without engines the speech routes
   answer "not configured" and the bridge stays on text.
2. **Speech engines** in a config file of their own beside `loomcycle.yaml`
   (for example `config/voice.yaml`, which a release does not overwrite):
   `speech:` and `transcription.stt:`, plus the two ffmpeg helpers. With
   conversion workers these settings only switch the conversion on: the
   `conversion-worker` containers run their own commands, which
   `docker-compose.yaml` sets (`LOOMCYCLE_WORKER_MEDIA_COMMAND`,
   `LOOMCYCLE_WORKER_ENCODE_COMMAND`); change a command there. A Telegram voice note is OGG/Opus, and an
   engine that reads WAV only (Qwen3-ASR on Ollama) needs it converted;
   Telegram shows only Opus or MP3 as a voice note, so replies need encoding:
   ```yaml
   transcription:
     stt:
       media: { command: "ffmpeg -nostdin -i {in} -ac 1 -ar 16000 -f wav {out}" }
   speech:
     format: ogg
     encode: { command: "ffmpeg -nostdin -i {in} -c:a libopus -b:a 32k {out}" }
   ```
   `GET /v1/_speech` should list both directions and `ogg` among the formats.
3. **The bridge:** `TELEGRAM_BRIDGE_VOICE=1`, and
   `TELEGRAM_BRIDGE_RATE_PER_MINUTE=12` or more: a voice turn takes three starts
   from the user's rate. Restart the bridge, so it asks for fresh tokens with
   the grant.

In a private chat a voice note is transcribed and answered in text, then as a
voice note captioned "AI voice". `/voice on|off|auto` changes when replies are
spoken. If a voice note gets "I can only read text for now.", check that user's
`effective.surfaces.transcription` in `GET /v1/_me`.

---

## Upgrading an existing deployment to 1.108.0

The steps below take a stack on an older release to 1.108.0. The numbered list is
the order; the notes after it are what changed underneath you.

1. **Back up.** Dump both databases and keep the old files:
   ```bash
   docker compose exec postgres pg_dump -U loomcycle loomcycle        > loomcycle.sql
   docker compose exec postgres pg_dump -U loomcycle loomcycle_sqlmem > loomcycle_sqlmem.sql
   cp docker-compose.yaml docker-compose.yaml.bak && cp -r config config.bak
   ```
   Move `config.bak` OUT of the deploy directory's `config/` tree: every `*.yaml`
   under `/config` is loaded.
2. **Check the Ollama host** before anything else. It must run Ollama **0.35 or
   later** (decision models) and have pulled every model `config/loomcycle.yaml`
   names:
   ```bash
   docker compose exec tailscale wget -qO- http://100.x.x.x:11434/api/version
   docker compose exec tailscale wget -qO- http://100.x.x.x:11434/api/tags
   ```
   Needed: `nimble`, `clef`, `bge-m3`, and the chat models behind `local-small`,
   `local-medium`, `local-high` and `local-dense`. A model that is not listed is
   skipped as a tier candidate without an error, and the run goes to a paid provider.
3. **Sync the files** from the repo: `docker-compose.yaml` and
   `config/loomcycle.yaml`. Keep your own `OLLAMA_BASE_URL`, hostnames and Access
   settings. In `.env.insecure`:
   - remove `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` and `LOOMCYCLE_OLLAMA_LOCAL_NUM_GPU`
     (the YAML sets them now; the first, left set, would win over the YAML's
     `num_ctx`, and the second is no longer read);
   - remove `LOOMCYCLE_SCHEDULER_FIRE_TIMEOUT_SECONDS` if present (no longer read).
   In `.env.secure`, add `GEMINI_API_KEY` if you want the Gemini candidates, and
   `OLLAMA_API_KEY` for the hosted-Ollama alias. A provider with no key is skipped.
   If `pgdata` is still mounted at `/var/lib/postgresql/data`, leave your working
   mount as it is; the compose file now mounts the parent, which is what pg18 needs
   on a fresh install.
4. **Pull, then migrate with the runtime stopped.** The migrations up to 0097
   include an index on `runs` that is built inside its transaction and holds writes
   to that table while it runs.
   ```bash
   make pull
   docker compose --env-file .env.insecure --env-file .env.secure stop loomcycle
   make migrate            # exits 0
   make up
   ```
   The runtime image is pulled now, not built: `loomcycle.Dockerfile` is gone.
5. **Verify.** `curl -s https://app.loomcycle.cloud/healthz` reports `1.108.0`.
   In the runtime log, the resolve probe lists the Ollama models, and there is no
   `kind` warning. The Web UI's Routing page shows which Gemini model each pattern alias
   resolved to. `GET /v1/_decide/models` lists `decide` and `decide-deep`.
6. **Backfill embeddings** if this deployment had no embedder before. Rows written
   earlier have no vector and are not found by semantic search until
   `POST /v1/_memory/reembed?tenant=<id>` has run for each tenant (admin bearer; it
   refuses an admin call that names no tenant).

What changed, for this stack:

- **Models and tiers come from `config/loomcycle.yaml`**, the same set the TrueNAS
  deployment uses. Before, this stack ran on the presets' defaults.
- **Memory is switched on end to end**: an embedder (`bge-m3`), a decision-model
  reranker (`nimble`), and the hourly `memory-consolidation` schedule. Until now
  what agents added to memory was queued and never consolidated.
- **Decision models** are available (`decide`, `decide-deep`), and the two chat
  agents hold the `Decision` tool.
- **The hook registry is gone.** Migration 0083 drops the `hooks` table and
  `/v1/hooks` no longer exists. Anything that registered a hook at startup must
  attach it to the agent definition instead.
- **Tokens are held to their scopes over MCP.** The landing mints
  `substrate:tenant,runs:create`, which covers everything in a tenant. A token you
  minted by hand with `runs:create` alone can no longer read runs.
- **Minting needs an explicit scope list**; an omitted one is refused.
- **Unset scope grants no longer deny.** An agent holding `Memory` with no
  `memory_scopes` reaches the calling user's data (and the tenant's, for a
  non-isolated member). The `chat/*` agents write the tenant's shared memory.
- **The tailnet range counts as private** for `WebFetch` / `HTTP`. An agent that
  must fetch from a tailnet host needs `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`.
  The Ollama provider and SearXNG are not affected.

---

## Upgrading to 1.122.0: access control and the run inbox

1.122.0 adds access control (rule lists, groups and bindings, written per tenant)
and keeps the files tools return in a run inbox under a `dynamic_root` volume. The
compose file and `config/loomcycle.yaml` in this directory carry both, so the
automatic deploy picks them up. One step is by hand, once, on the host, **before**
the first deploy that carries them: create the `dynamic` directory with the
runtime's owner. Docker would otherwise create it as root, and the runtime (uid
65532) could not write to it; every returned file would come back as
`[file not kept: …]`.

```bash
ssh -t "$HOST" "cd '$DEPLOY' && mkdir -p dynamic && sudo chown 65532:65532 dynamic"
```

- **Mode.** The compose file sets `LOOMCYCLE_ACL` to `enforce` (it was `shadow`
  until 1.147.0): the rules decide, and every token class has a built-in list
  that reproduces its scope gates' reach. To go back, put `LOOMCYCLE_ACL=shadow`
  in the host's `.env.insecure` — it overrides the compose default — and
  recreate `loomcycle`; `shadow` lets the scope gates decide and only logs
  `authz: acl_shadow_diverged …`.
- **Who writes rules.** Website sign-ups are members of one shared tenant (the
  landing's `LANDING_TENANT`, `loomcycle-dev`); its tenant operators manage the
  lists for it in **Settings → Access**. Telegram users are isolated users of
  the tenant `telegram-dev`. `config/loomcycle.yaml` declares no lists.
- Schedules and webhooks created before 1.122.0 record no author, so they fire
  unnarrowed until re-saved. Snapshots do not carry lists, groups or bindings.

## Upgrading to Web UI sessions and the password gate

The first release with RFC FA P0 + P2 (Web UI sessions, the password gate,
`auth:manage`) is carried here by `config/loomcycle.yaml` (the `auth:` block)
and the compose file (`LOOMCYCLE_PUBLIC_URL`). The automatic deploy applies
both, so do these host steps **before** that release is deployed. The plan
behind them is [`AUTH-INTEGRATION.md`](AUTH-INTEGRATION.md), phase 1.

1. **`LOOMCYCLE_SECRET_KEY` must be set** in `.env.secure`. The password gate
   derives its pepper and the TOTP secret key from it, and **refuses to load
   without it**: the runtime would crash-loop on `a password gate needs
   LOOMCYCLE_SECRET_KEY`. Check that the running server already uses one
   (this prints a count, not the key):

   ```bash
   ssh "$HOST" "cd '$DEPLOY' && docker compose logs loomcycle 2>&1 | grep -c 'pepper derived from LOOMCYCLE_SECRET_KEY'"
   ```

   A count above 0 means it is set; nothing to do. If it is 0, the key is
   being added for the first time. Operator tokens minted before then are
   stored unpeppered and stop authenticating until they are rewrapped. So
   generate a key (`openssl rand -base64 32`), add `LOOMCYCLE_SECRET_KEY=…`
   to `.env.secure`, recreate `loomcycle`, then review and rewrap:

   ```bash
   C="docker compose --env-file .env.insecure --env-file .env.secure exec loomcycle loomcycle"
   $C tokens rewrap                                  # lists the unpeppered rows and a digest; writes nothing
   $C tokens rewrap --def-id <id> --def-id <id>      # rewrap the ones you minted (or --all-listed <digest>)
   ```

   Keep the key: losing it ends every session and makes every password,
   TOTP secret and stored credential unreadable.
2. **`LOOMCYCLE_PUBLIC_URL`** comes from the compose file
   (`https://app.loomcycle.cloud`). Leave the Cloudflare tunnel's Host
   header as it is (don't set `httpHostHeader`): loomcycle treats a request
   whose Host matches this URL as HTTPS and issues the `__Host-lc_session`
   cookie.
3. **Point the tunnel at the edge network.** The compose file adds an `edge`
   network that only cloudflared (fixed address `10.253.253.2`) and the
   runtime join, and the config trusts `CF-Connecting-IP` from that address
   alone. In the Cloudflare dashboard, change the `app.loomcycle.cloud`
   route's service from `http://tailscale:8787` to
   `http://loomcycle-edge:8787` after the deploy that adds the network. Until
   you do, the runtime sees every sign-in as coming from cloudflared's
   `loomnet` address: logins still work, but one attacker's failures slow
   everyone's (never spoofable either way). Make the change right after the
   deploy: no one has a password yet at that point (accounts start with the
   landing's signup, phases 2–3), so the window costs nothing if it's short.
   If `10.253.253.0/29` collides with a network on the host, change the
   subnet, cloudflared's `.2`, tailscale's `.3`, the `ip_range` and
   `auth.trusted_proxies` together.
4. **After the deploy, enable the landing's accounts** when you're ready:
   mint its `auth:manage` token and set its settings as in
   [Enabling accounts](#enabling-accounts-password-gate-optional-until-phase-5).
   Until then the site keeps the token vault.
5. **Check:** `https://app.loomcycle.cloud/ui/login` offers both the token
   box and "loomcycle.cloud account". Existing tokens keep working: the
   mode stays `token` until plan phase 6.

## Upgrading to 1.147.0: Telegram gate, enforced access control, MFA

The compose file and `config/loomcycle.yaml` in this directory move the stack to
1.147.0 with three changes to its security posture. Do the host steps **before**
the deploy that carries them: with a variable missing, `docker compose` refuses
to start (the old containers keep running) rather than crash-loop the runtime.

1. **Secrets and settings first.**
   - `LOOMCYCLE_SECRET_KEY` must be in `.env.secure`; the compose file now
     requires it. 1.147.0 refuses to start with more than one principal and no
     key, and this stack has several (the `auth:manage` token, the minted
     tokens). It is already set where the password gate runs.
   - The Telegram gate key: make the pair as in
     [Telegram bridge](#telegram-bridge-optional) step 3, put
     `TELEGRAM_BRIDGE_GATE_KEY` in `.env.secure` and
     `LOOMCYCLE_TELEGRAM_GATE_PUBLIC_X` in `.env.insecure`. The public half is
     required even if the bridge stays off.
   - Remove `TELEGRAM_BRIDGE_LOOMCYCLE_TOKEN` from `.env.secure` (the compose
     file no longer reads it) and, if `.env.insecure` pins
     `BRIDGE_TELEGRAM_VERSION`, set it to `0.5.0` or later, or drop the line.
2. **Before enforcing access control, read what shadow saw.** Under `shadow` an
   explicit deny a tenant operator wrote in Settings → Access was only logged;
   under `enforce` it holds. Count the divergences the running server logged:

   ```bash
   ssh "$HOST" "cd '$DEPLOY' && docker compose logs loomcycle 2>&1 | grep -c acl_shadow_diverged"
   ```

   0 means enforce changes nothing anyone did since the last restart. Otherwise
   read those lines (they name the question and the list) and fix the list, or
   keep `LOOMCYCLE_ACL=shadow` in `.env.insecure` for now.
3. **Tell password users about the authenticator.** The `cloud` gate now has
   `require_mfa: true`. An account with neither an authenticator app nor a
   passkey is refused at its next password sign-in (`403
   mfa_enrolment_required`). Ask members to add one at `/ui/account` before
   the deploy; a Web UI session already open stays open after it, so they can
   still do it then. Anyone locked out needs a reset link from a tenant
   operator (`POST /v1/_authgate/cloud/resets` `{tenant, subject}`), which
   enrols the app.
4. **Deploy**, then check: `/healthz` reports `1.147.0`; `make logs S=loomcycle`
   shows no config error; with the bridge on, `make logs S=telegram-bridge`
   shows "telegram-bridge listening", and a message to the bot is answered. The
   first message of each existing Telegram user links the user the bridge
   made (`telegram-<id>`); a new person waits for approval in **Users**
   (tenant `telegram-dev`).
5. **Retire the bridge's old operator token** (`telegram-dev`, scope
   `substrate:tenant`) in **Settings → Tokens** once the bridge answers through
   the gate.

**Rolling back:** `LOOMCYCLE_ACL=shadow` in `.env.insecure` undoes the access
control change alone. For MFA, set `require_mfa: false` on the `cloud` gate. For
the bridge, the previous compose file and config (the deploy keeps a copy of
both) with `TELEGRAM_BRIDGE_LOOMCYCLE_TOKEN` back in `.env.secure` and a token
minted again. A user the gate linked keeps the subject `telegram-<id>`, so the
token-mode bridge finds them again; a person the gate created (`telegram:<id>`)
starts over as a new `telegram-<id>` user.

## Routine upgrades

The image versions are variables in `docker-compose.yaml`:

| Variable | Sets | Default in the compose file |
|---|---|---|
| `LOOMCYCLE_VERSION` | the `loomcycle-browser` tags (runtime and migration) and the `loomcycle-worker` tag | the release this directory was written for |
| `LOOMCYCLE_WS_WORKER_VERSION` | the `loomcycle-ws-worker` tag and the `loomcycle-workspace-browser` session image | the release this directory was written for (`1.196.0`; the worker image exists from `1.171.0`, the filter role from `1.175.0`) |
| `LOOMBOARD_VERSION` | the `ghcr.io/denn-gubsky/loomboard` tag of the hosted board (`X.Y.Z`, no `v`) | the loomboard release this directory was written for |

Put them in a `versions.env` file next to the compose file; the Makefile passes it
when it exists. Then `make pull && make up`. If the new version bumped the schema,
`loomcycle-migrate` re-runs automatically on the next `up`.

- A **minor** release (`x.y.0`): move `LOOMCYCLE_VERSION` and
  `LOOMCYCLE_WS_WORKER_VERSION` together.
- A **patch** release (`x.y.1`): move only `LOOMCYCLE_VERSION`. The workspace
  worker and its session image are published on minor releases only; a worker of
  another build is logged, not refused.

Read the release's notes in `REVISIONS.md` first; a jump across several minors
needs the steps in the section above.

## Upgrading to conversion workers (RFC GO)

The first release with conversion workers changes the stack: the runtime and the
migration run `loomcycle-browser`, two `conversion-worker` containers
(`loomcycle-worker`) do every file conversion, and `loomcycle-media` is no longer
published. Before that release is deployed, on the host:

1. Add `LOOMCYCLE_WORKER_TOKEN=$(openssl rand -hex 32)` to `.env.secure`. Without
   it the new compose file does not load, and the deploy script stops and says so
   without touching the running stack.
2. Install the new deploy script (step 2 of the automatic-deploy setup below:
   `install -m 755 deploy/loomcycle-cloud-deploy …/bin/`). The copy on the host
   waits for a `loomcycle-media` image of the new version, which never appears, so
   it would answer "not published yet" on every run and never deploy.

A rollback to an older release removes the worker containers before it starts the
old stack.

## Automatic deploys

`deploy/loomcycle-cloud-deploy` deploys one release and checks the result. A
scheduled CI job calls it over SSH with a key that can do nothing else.

```
GitHub: tag vX.Y.Z --> images published
                              ^
Gitea runner, every 10 min:   | reads the newest release tags (public, no token)
   ssh deploy-key@host "deploy loomcycle X.Y.Z" / "deploy loomboard vX.Y.Z"
                              |
host: loomcycle-cloud-deploy --+--> backup, pull, up, check /healthz
```

Why a poll from Gitea: the host is reachable from the Gitea runner and not from
GitHub's runners, and a poll needs no credential on GitHub.

**What the key can do.** Its `authorized_keys` entry forces the script, and the
script treats what the caller sends as a request:

- the only requests are `deploy loomcycle <X.Y.Z>`, `deploy loomboard <vX.Y.Z>` and
  `status`;
- the tag must exist in the project's GitHub repository;
- it must not be older than what is deployed;
- the release's images must be published (for loomcycle `loomcycle-worker`,
  which a patch pushes a few minutes after `loomcycle-browser`, so its presence
  means both are there; for loomboard `ghcr.io/denn-gubsky/loomboard`); until it
  is, the script answers "not published yet" and the next run tries again.

So the key deploys a published release and nothing else. The deploy account can run
Docker, which is root on the host: whoever can push a release tag to either
repository decides what runs here.

**What a loomcycle deploy does:**

1. dumps both databases and copies the compose file, the config and `versions.env`
   to `~/work/loomcycle-cloud-deploy/backups/` (the last 10 are kept, failed
   attempts included);
2. copies this directory and `cloud-web/` from the release over the stack's files,
   when the release carries this script. `.env.insecure`, `.env.secure`,
   `versions.env`, the data directories and files the repository does not hold are
   left alone. **`config/loomcycle.yaml` and `docker-compose.yaml` on the host are
   overwritten**, so change them in the repository, not on the host.
   `searxng/` is the exception: the SearXNG container owns that directory once it
   has started, so the deploy leaves it alone — change `searxng/settings.yml` on
   the host. If the copy fails part-way, the files from step 1 are put back and
   the job fails;
3. writes the new versions, pulls, and runs `up -d --build` (the migration runs
   first, as on any `up`);
4. waits up to three minutes for `/healthz` to report the new version. If it does
   not, it rolls back and the job fails:
   - the runtime is stopped;
   - **if the database schema moved** (`schema_migrations` differs from what it was
     at step 1 — the new version's migration ran), the runtime's database is
     restored from the step-1 dump into a fresh database that then takes its name.
     The database the failed version left is kept as `loomcycle_failed_<stamp>`
     for a look at what went wrong; drop it when done. An old runtime cannot run
     on a newer schema, so without this the rollback would leave the stack down.
     Writes made between the dump and the failure are lost with it. The SQL
     Memory database is not restored: no migration changes it;
   - the compose file, the config and the versions are put back, the stack is
     started again, and the job waits for the old version to report healthy.
   If the database restore itself fails, the runtime is left stopped and the job
   says so; restore by hand from the step-1 dump.

A loomboard deploy pulls the release's image and restarts that one service, and
puts the previous version back if the new one does not answer. Nothing is built
on the host: loomboard publishes the image on each release (its
`docker/README.md`). The image comes from GHCR, whose package must be public;
the board's settings are environment variables of the `loomboard` service.

**Setup, once:**

1. On the host, install the script and create `versions.env` with what is running:
   ```bash
   mkdir -p ~/work/loomcycle-cloud-deploy/bin
   install -m 755 deploy/loomcycle-cloud-deploy ~/work/loomcycle-cloud-deploy/bin/
   printf 'LOOMCYCLE_VERSION=1.172.0\nLOOMCYCLE_WS_WORKER_VERSION=1.172.0\nLOOMBOARD_VERSION=0.4.0\n' > versions.env
   ~/work/loomcycle-cloud-deploy/bin/loomcycle-cloud-deploy status
   ```
2. A key pair for CI (`ssh-keygen -t ed25519 -N "" -f ~/work/loomcycle-cloud-deploy/ci_deploy`).
   Its public half goes into `~/.ssh/authorized_keys` as one line:
   ```
   command="/home/<user>/work/loomcycle-cloud-deploy/bin/loomcycle-cloud-deploy",restrict ssh-ed25519 AAAA... gitea-loomcycle-cloud-deploy
   ```
3. On the Gitea server, a repository holding `deploy/gitea-deploy.yml` as
   `.gitea/workflows/deploy.yml`, with Actions enabled. In its Settings → Actions:
   - secret **`DEPLOY_SSH_KEY`**: the private key (then delete it from the host);
   - variables **`DEPLOY_HOST`** (an address the runner reaches), **`DEPLOY_USER`**
     and **`DEPLOY_KNOWN_HOSTS`** (`ssh-keyscan -t ed25519 <host>`, after checking
     the fingerprint against the host's own key).
4. Run the workflow once by hand. With nothing new it reports "already deployed"
   twice.

Without the secret and `DEPLOY_HOST` the job reports "not configured" and passes.
When the script changes, install it again (step 1): the host's copy is not updated
by a deploy.

By hand on the host, the same requests work as arguments:
`loomcycle-cloud-deploy deploy loomcycle 1.109.0`. Logs are in
`~/work/loomcycle-cloud-deploy/logs/`.

---

## Workspace worker

Agents run commands in workspaces (the `Workspace` tool; the `dev-workspace`
preset's `dev/exec`) on the `workspace-worker` service: a workspace worker on the
**container engine**, which runs each workspace's commands in a session container
of its own on the host's Docker (read-only root, no capabilities, no network but
the runtime's egress routes). `config/loomcycle.yaml` turns workspaces on
(`workspace: {mode: remote}`); the worker attaches to the same loopback endpoint
as the conversion workers. Guide: [`../docs/WORKERS.md`](../docs/WORKERS.md),
"Workspace workers".

The worker never holds the host's Docker socket. The `docker-filter` service is
its only holder (RFC HJ): it forwards only what the worker's engine sends (its
session image and user, binds below its two directories, its own containers and
networks) and refuses the rest, logging each refusal. It speaks plain HTTP with
no authentication, and the worker shares the runtime's netns, where a TCP port,
even on the loopback, would be open to every container in it (the runtime, the
conversion workers, tailscale). So the filter listens on **no TCP port**: it
listens on a Unix socket (0600, uid 65532) in the `docker-filter-socket` volume,
which only the filter and the worker mount, and the worker reaches it through
`DOCKER_HOST=unix:///run/docker-filter/docker.sock` (mounted read-only: it can
connect, not replace the socket). At start the worker asks the socket whether
it is the filter (the filter marks every answer) and logs that it talks to the
docker filter; it warns about a raw Docker socket only when the answer lacks
that mark. A worker older than this check logs that warning even behind the
filter. The filter is still the one privileged
component of the stack, so give the host to this stack alone. It needs **Docker 25 or newer** on the host, and the
worker and the filter must run the same release (one
`LOOMCYCLE_WS_WORKER_VERSION` sets both; 1.175.0 or later).

**Turn it on, once:**

1. The two host directories, mounted at the same path inside the worker so the
   host's Docker finds what the worker names, owned by the worker's uid:
   ```bash
   sudo mkdir -p /srv/loomcycle/workspaces /srv/loomcycle/wse
   sudo chown 65532:65532 /srv/loomcycle/workspaces /srv/loomcycle/wse
   sudo chmod 0700 /srv/loomcycle/workspaces /srv/loomcycle/wse
   ```
   Other paths go in `.env.insecure` as `WORKSPACE_DIR` and `WORKSPACE_EGRESS_DIR`
   (keep the second short: it holds Unix sockets).
2. `DOCKER_GID` in `.env.insecure`: the group of the socket, for the `docker-filter`,
   `stat -c %g /var/run/docker.sock`.
3. Mint the worker's token, with the single scope `workers:attach`, shared across
   tenants (the container engine allows that), as the admin:
   ```bash
   loomcycle operator-token create --target https://app.loomcycle.cloud \
     --name cloud-ws1 --tenant loomcycle-dev --scopes workers:attach --worker-shared
   ```
   Put the token it prints in `.env.secure` as `WORKSPACE_WORKER_TOKEN=…`. It is not
   `LOOMCYCLE_WORKER_TOKEN` (the conversion workers' token never attaches a
   workspace worker).
4. Add `workspace` to `COMPOSE_PROFILES` in `.env.insecure`
   (`COMPOSE_PROFILES=workspace` or `workspace,telegram`), then `make up`.
5. Check: `make logs S=workspace-worker` shows it attached, and a `dev/exec` run of
   `{"commands":["python3 --version"]}` answers.

**Upgrading from the builder sidecar** (before 1.172.0): the `sandbox` and
`dev-exec` presets, the `builder-sidecar` service, `SANDBOX_AUTH_TOKEN`,
`SANDBOX_IMAGE`, `SANDBOX_MAX_*`, `LOOMCYCLE_BASH_ENABLED` and the
`LOOMCYCLE_BASHBOX_FALLBACK_*` variables are gone (1.172.0 refuses to start while
one of the variables is set, naming it). Take this directory's `.env.insecure.example`
lines for `LOOMCYCLE_PRESETS` and the workspace worker, delete the others from
`.env.insecure` and `SANDBOX_AUTH_TOKEN` from `.env.secure`, follow the steps above,
and remove the old `loom-dev` network once the stack is up:
`docker network rm loom-dev`. In `versions.env`, `LOOMCYCLE_SIDECAR_VERSION` is no
longer read; the deploy script writes `LOOMCYCLE_WS_WORKER_VERSION` in its place.


### A worker for C++ and Go builds (optional)

The session image has Python and Node but no Go, gcc or cmake, and a session cannot
install them (read-only root, non-root user). For agents that build C, C++ or Go,
run a **second** workspace worker on an image that has them, telling it which
toolchains to probe for (`LOOMCYCLE_WORKSPACE_TOOLCHAINS`); the runtime then places
a workspace that asks for `go` or `cpp` on it. Guide:
[`../docs/WORKSPACES.md`](../docs/WORKSPACES.md) "Toolchains".

1. **Build the image on the host.** loomcycle publishes no such image;
   [`../deploy/workspace-images/Dockerfile.dev`](../deploy/workspace-images/Dockerfile.dev)
   is an example (`FROM` the workspace session image, plus Go, gcc/g++, make, cmake
   and pkg-config). Add what your builds need, then build it on the host, whose
   Docker runs the sessions, with the release in `versions.env`
   (`LOOMCYCLE_WS_WORKER_VERSION`):
   ```bash
   mkdir -p ~/images && cd ~/images
   curl -fsSLO https://raw.githubusercontent.com/denn-gubsky/loomcycle/main/deploy/workspace-images/Dockerfile.dev
   docker build -f Dockerfile.dev --build-arg LOOMCYCLE_WORKSPACE_VERSION=1.172.0 \
     -t loomcycle-workspace-dev:1.172.0 .
   ```
   Build it again under the new tag each time the deploy moves the release.
2. **Its own two directories** (a worker removes workspaces it does not know from
   its root, so two workers never share one):
   ```bash
   sudo mkdir -p /srv/loomcycle/workspaces-dev /srv/loomcycle/wsed
   sudo chown 65532:65532 /srv/loomcycle/workspaces-dev /srv/loomcycle/wsed
   sudo chmod 0700 /srv/loomcycle/workspaces-dev /srv/loomcycle/wsed
   ```
3. **The service**, in a `docker-compose.override.yaml` beside `docker-compose.yaml`
   (compose reads it with the main file, and the deploy script replaces only the
   main file). It reuses `WORKSPACE_WORKER_TOKEN` (a worker is known by its token
   and its `--id`, so one `workers:attach` token serves both) and runs under the
   same `workspace` profile:
   ```yaml
   services:
     workspace-worker-dev:
       image: denngubsky/loomcycle-ws-worker:${LOOMCYCLE_WS_WORKER_VERSION:-1.196.0}
       profiles: [workspace]
       command: [--role, workspace, --id, cloud-ws-dev]   # keep the id: it owns the workspaces on disk
       restart: unless-stopped
       network_mode: "service:tailscale"
       environment:
         DOCKER_HOST: unix:///run/docker-filter/docker.sock   # docker-filter-dev, never the daemon's socket
         LOOMCYCLE_WORKER_DISPATCHER: 127.0.0.1:7788
         LOOMCYCLE_WORKER_INSECURE: "1"
         LOOMCYCLE_WORKER_TOKEN: ${WORKSPACE_WORKER_TOKEN:-}
         LOOMCYCLE_WORKSPACE_ROOT: /srv/loomcycle/workspaces-dev
         LOOMCYCLE_WORKSPACE_ENGINE: container
         LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE: loomcycle-workspace-dev:${LOOMCYCLE_WS_WORKER_VERSION:-1.196.0}
         LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_DIR: /srv/loomcycle/wsed
         LOOMCYCLE_WORKSPACE_TOOLCHAINS: python,node,go,c,cpp,cmake,make
       volumes:
         - docker-filter-dev-socket:/run/docker-filter:ro   # its own filter's socket
         - /srv/loomcycle/workspaces-dev:/srv/loomcycle/workspaces-dev
         - /srv/loomcycle/wsed:/srv/loomcycle/wsed
       read_only: true
       tmpfs:
         - /scratch:size=1g,mode=0700,uid=65532,gid=65532
       cap_drop: [ALL]
       security_opt: ["no-new-privileges:true"]
       depends_on:
         loomcycle:
           condition: service_healthy
         docker-filter-dev:
           condition: service_started
     docker-filter-dev:   # the only holder of the socket for this worker; its own socket volume
       image: denngubsky/loomcycle-ws-worker:${LOOMCYCLE_WS_WORKER_VERSION:-1.196.0}
       profiles: [workspace]
       command: [--role, docker-filter, --id, cloud-ws-dev]   # the worker's own id
       restart: unless-stopped
       network_mode: "service:tailscale"
       group_add: ["${DOCKER_GID:-}"]
       environment:
         LOOMCYCLE_DOCKER_FILTER_LISTEN: unix:///run/docker-filter/docker.sock
         LOOMCYCLE_WORKSPACE_ROOT: /srv/loomcycle/workspaces-dev
         LOOMCYCLE_WORKSPACE_ENGINE: container
         LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE: loomcycle-workspace-dev:${LOOMCYCLE_WS_WORKER_VERSION:-1.196.0}
         LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_DIR: /srv/loomcycle/wsed
       volumes:
         - /var/run/docker.sock:/var/run/docker.sock   # PRIVILEGED — host Docker control
         - docker-filter-dev-socket:/run/docker-filter
         - /srv/loomcycle/workspaces-dev:/srv/loomcycle/workspaces-dev:ro
         - /srv/loomcycle/wsed:/srv/loomcycle/wsed:ro
       read_only: true
       cap_drop: [ALL]
       security_opt: ["no-new-privileges:true"]
       mem_limit: 256m
   volumes:
     docker-filter-dev-socket:   # mounted by these two services only
       driver_opts: {type: tmpfs, device: tmpfs, o: "size=1m,uid=65532,gid=65532,mode=0700"}
   ```
   Then `make up`. The host's Docker uses the local image and does not try to pull
   it.
4. **Check.** `make logs S=workspace-worker-dev` names the toolchains it found
   (`commands run in a container per workspace … toolchains="[python node go c cpp
   cmake make]"`) and warns for a declared one its image lacks. An agent asks with
   `Workspace op=open` and `"toolchains": ["cpp", "cmake"]`, or is pinned to them
   with `toolchains:` in its `workspace` grant; `Workspace op=toolchains` lists what
   is on offer.

Go modules reach a session only through egress routes named `goproxy` and `gosum`,
which you add in `config/loomcycle.yaml` under `workspace.egress.routes` and name in
the agent's grant; C and C++ have no package route, so their libraries come from the
image or the repository. Leave `python,node` out of the list if general workspaces
should stay on the first worker.

---

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `loomcycle-migrate` exits 1, `connection refused` | Postgres not up yet, or the DSN password ≠ `POSTGRES_PASSWORD`. Check `make logs S=postgres`. |
| runtime logs `sqlmem: … permission denied to create role` | The DSN role lacks `CREATEROLE`. The init makes `loomcycle` a superuser (has it); if you swapped to a non-super role, `ALTER ROLE loomcycle CREATEROLE;`. |
| runtime refuses to start, pgvector missing | pgvector binaries absent — use the `pgvector/pgvector:pg18` image (it ships them); wipe `pgdata/` and re-init if the first migrate ran before pgvector existed. |
| runtime restarts in a loop, log `a password gate needs LOOMCYCLE_SECRET_KEY` (or `…LOOMCYCLE_PUBLIC_URL`) | The `auth:` block's password gate needs both. Set the missing one (see "Upgrading to Web UI sessions"), or comment out the `cloud:` gate in `config/loomcycle.yaml` to boot without it. |
| Web UI sign-in on `app.loomcycle.cloud` sets `lc_session` (not `__Host-lc_session`) and the log warns about plain HTTP; in strict mode it fails with `insecure_transport` | The tunnel rewrites the Host header, so loomcycle can't tell the request came through HTTPS. Remove `httpHostHeader` from the tunnel's route. |
| `app.loomcycle.cloud` → 502 / 1033 | The tunnel route must target `http://loomcycle-edge:8787` (or the older `http://tailscale:8787`; never `loomcycle:…`); confirm `cloudflared` is `running`, attached to the `edge` network, and the hostname exists in the dashboard. |
| landing status strip grey / config "not published" | `LOOMCYCLE_PUBLIC_CONFIG=1` must be set (it is by default); confirm the landing can reach `tailscale:8787` (`make logs S=landing`). |
| `landing` exits at boot: `FATAL: CF_ACCESS_TEAM_DOMAIN + CF_ACCESS_AUD required` | Set both in `.env.insecure` from the Access app (Phase 4), or `MINT_DEV_ALLOW_UNVERIFIED=1` for local testing only. `FATAL: LOOMCYCLE_ADMIN_TOKEN is required` → `LANDING_TENANT` is empty (per-person mode, which mints): set the token in `.env.secure`, or set `LANDING_TENANT` back. `FATAL: LANDING_TENANT must be …` → it is not a tenant id (letters, digits, `-`, `_`). |
| **Request access** → `Sign-ups are paused until the runtime is updated` (`503 approval_unavailable`); landing log `signup refused: runtime version … below LANDING_MIN_RUNTIME_VERSION` | The runtime is older than the first release that holds sign-ups for approval, or reports no release version (`devel`/`unknown` from a local build). Upgrade the runtime; lower `LANDING_MIN_RUNTIME_VERSION` only if that release really has the pending status. |
| **Request access** → `Too many requests for access right now` (`429 signup_limit`) | The shared tenant reached its 20 new invites for the day or 50 live website invites. Approve or remove pending users and revoke stale invites in the app, or wait a day. |
| **Create token** → `not signed in` (401) | The Access cookie isn't present — the `/api` Access app is missing/misconfigured, or you didn't complete the Google login. Verify the app protects `loomcycle.cloud` path `api` and `CF_ACCESS_AUD` matches. |
| **Create token** → `502 upstream …` | The landing reached loomcycle but the mint failed: `LOOMCYCLE_ADMIN_TOKEN` isn't a valid admin bearer (must equal `LOOMCYCLE_AUTH_TOKEN`), or the runtime is down. Check `make logs S=landing`. |
| **Create your workspace** → `Accounts are not enabled` (`503 auth_gate_not_configured`) | `LOOMCYCLE_AUTH_MANAGE_TOKEN` isn't reaching the landing — set it in `.env.secure` and `make up`. |
| **Create your workspace** → error, `make logs S=landing` shows `account upstream signup: 400 invalid_return_to` | `LANDING_SIGNUP_RETURN_TO` is not in the gate's `allowed_return_to` **verbatim** (exact match, query string included). |
| landing logs `account upstream …: 404 gate_not_found` | `LANDING_AUTH_GATE` doesn't name a `kind: password` gate in `config/loomcycle.yaml`, or the runtime predates the password gate. |
| landing logs `account upstream …: 401 …` or `403 insufficient_scope` | `LOOMCYCLE_AUTH_MANAGE_TOKEN` is not a live `auth:manage` token (retired, or minted with another scope). |
| site shows `link_mismatch` | The runtime's `LOOMCYCLE_PUBLIC_URL` differs from `LANDING_APP_URL`; make them equal. |
| **Reset my password** → "recovery for owners is turned off" | The gate lacks `manager_may_recover_owners: true`; the owner changes the password in the app (`/ui/account`) instead. |
| Ollama unreachable from loomcycle | Use the **raw tailnet IP** in `OLLAMA_BASE_URL` (MagicDNS is unavailable in the shared netns); confirm `tailscale status` shows the peer. |
| `tailscale` unhealthy | Bad/expired `TS_AUTHKEY`, or `/dev/net/tun` missing; check `make logs S=tailscale`. |
| A tool's file shows as `[file not kept: …]` | No `dynamic_root` volume, or the runtime cannot write it: `./dynamic` must exist and be owned by 65532 (see *Upgrading to 1.122.0*). |
| `403 {"code":"acl_denied", …}` on a request that worked before | `LOOMCYCLE_ACL=enforce` and no rule allows it, or a deny bound to the caller. The body names the rules; **Settings → Access → Simulator** shows every rule considered. Set `shadow` while you fix the list. |
| `503 acl_unavailable` | The caller's rules could not be read (a Postgres fault). Under `enforce` the request is refused rather than admitted. |
| A `Workspace` call or a `dev/exec` run fails: no workspace worker | The `workspace-worker` service is not running (`workspace` missing from `COMPOSE_PROFILES`), or its token is refused: `make logs S=workspace-worker` says why. `WORKSPACE_WORKER_TOKEN` must be a minted `workers:attach` token, never `LOOMCYCLE_WORKER_TOKEN`. |
| The `docker-filter` exits, `permission denied` on `/var/run/docker.sock` | `DOCKER_GID` is unset or not the socket's group (`stat -c %g /var/run/docker.sock`). |
| Every `open` fails `making the workspace: … permission denied` | The workspace or egress directory is not owned by 65532, or is missing (see "Workspace worker"). |
