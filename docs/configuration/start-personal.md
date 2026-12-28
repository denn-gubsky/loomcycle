# Start: personal profile

[All configuration pages](../CONFIGURATION.md)

For one person on one machine. The store is SQLite, the server listens on `127.0.0.1:8787`, and the models are local (Ollama), cloud, or both. The `personal` preset supplies the model routing and four agents: `chat/medium`, `chat/local`, `chat/local-small` and `doc/manager` (the document agent).

Do these in order.

**1. Write the config and the secrets file.**

```sh
loomcycle init
```

This writes two files to `~/.config/loomcycle/`: `loomcycle.yaml`, and the secrets file `auth.env` (mode `0600`) with a generated `LOOMCYCLE_AUTH_TOKEN`. loomcycle finds both without a flag. The yaml has one active line, and that line is the whole minimum yaml:

```yaml
presets: [personal]
```

Everything else in the file is commented out and is yours to turn on. Anything you write there is merged over the preset, key by key.

**2. Give it a model.** One of these, or both:

- **A cloud key.** Add one line to the secrets file: `ANTHROPIC_API_KEY=…`, or the `OPENAI_API_KEY`, `DEEPSEEK_API_KEY` or `GEMINI_API_KEY` line. A provider with no key is skipped.
- **Local models.** Run [Ollama](https://ollama.com) on `http://localhost:11434` and pull a model that the preset's patterns match (`loomcycle presets show local` lists the patterns). If your Ollama is at another address, set `OLLAMA_BASE_URL` in your shell profile.

With both, local models are tried first and the cloud is the fallback. The minimum secrets file is therefore two lines:

```sh
# ~/.config/loomcycle/auth.env
LOOMCYCLE_AUTH_TOKEN=          # written by init
ANTHROPIC_API_KEY=             # or another provider's key; no key line at all with Ollama
```

**3. Decide where the data goes.** Unless you set `LOOMCYCLE_DATA_DIR`, the SQLite store is created in `./data`, relative to the directory you start `loomcycle` in. To have one store whatever directory you start from, set an absolute path in your shell profile, for example `export LOOMCYCLE_DATA_DIR="$HOME/loomcycle-data"`.

**4. Check, then start.**

```sh
loomcycle doctor     # config, storage, port, and which provider keys are set
loomcycle            # starts on 127.0.0.1:8787
```

`loomcycle doctor` must end with `0 failures`. A provider with no key is a warning, not a failure.

**5. Open the Web UI** at <http://127.0.0.1:8787/ui>, paste the token from the secrets file, and start a chat with `chat/medium`.

**6. Back it up.** Your chats, memory and documents are in the data directory, and the token and keys in `~/.config/loomcycle`. [`BACKUP.md`](../BACKUP.md#personal-profile-sqlite) has the commands. Take a backup before each upgrade: it is the only way back.

With `loomcycle init --no-token` in step 1 there is no token and no secrets file: the server accepts every caller, which it allows only on a loopback address. It still refuses a request a web page sends from another site, a request for a host name that is not this server's, and a write that is not `application/json` ([`SECURITY.md`](../../SECURITY.md)).

The profile turns on nothing that reaches outside the runtime. Each of these is something you add yourself:

| To add | Set | Details |
|---|---|---|
| Files for the agents | A `volumes:` entry in `loomcycle.yaml` that names a directory | [9d](volumes.md#9d-filesystem-volumes--per-agent-rorw-scopes-rfc-ah) |
| Web access | `LOOMCYCLE_HTTP_HOST_ALLOWLIST` in the environment, and `BRAVE_API_KEY` in the secrets file for search | [`TOOLS.md`](../TOOLS.md), [`SEARCH.md`](../SEARCH.md) |
| A shell | `workspace.mode: local` in `loomcycle.yaml`, and the `Workspace` tool with a `workspace` grant for the agent. Commands run on this machine as your user, which is not a sandbox. (`Bash` and `Bashbox` were removed in v1.172.0.) | [`WORKSPACES.md`](../WORKSPACES.md) |
| A larger local context window | `providers.ollama-local.options.num_ctx` in `loomcycle.yaml` | [6b](local-models.md#6b-local-models-ollama--configuring--slow-model-advice) |
| Durable memory | `presets: [personal, memory]`, and `scheduled_runs.memory-consolidation.enabled: true` | [`MEMORY-ARCHITECTURE.md`](../MEMORY-ARCHITECTURE.md) |
| Postgres instead of SQLite | Three things. `LOOMCYCLE_PG_DSN` in the secrets file selects Postgres. `LOOMCYCLE_SQLMEM_PG_DSN`, the connection string of a second database, keeps SQL Memory and Documents on; without it they are off on Postgres. The schema is not applied at start, and the server stops on an empty database: run `loomcycle migrate up --config ~/.config/loomcycle/loomcycle.yaml` once (with `--config` the command reads the secrets file beside that yaml; without it, it reads the connection string from the environment only), or set `LOOMCYCLE_PG_AUTOMIGRATE=1` | [`POSTGRES.md`](../POSTGRES.md) |

[`examples/profiles/personal/`](../../examples/profiles/personal/) has the same configuration as three files to copy, for running from a directory of your own with `--config`.
