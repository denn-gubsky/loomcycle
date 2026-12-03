# chat bundle

Two general-purpose **conversational agents** for direct chatting in the
loomcycle interactive `/run` terminal:

| Agent | Routing | Use it for |
|---|---|---|
| **`chat/medium`** | `tier: middle` | Everyday chat that routes per your `provider_priority` (cloud-capable, falls back across providers). |
| **`chat/local`** | `tier: high` (cloud; the name is historical) | Chat with structural (`stateful`) context compaction. The `/run` terminal cannot steer or park it. |
| **`chat/local-small`** | pinned `model: local-small` → **ollama-local** | Private / offline chat that runs entirely on your local model and never leaves the box. |

This is a **first-class, reusable bundle** — not an `examples/` experiment.

```
bundles/chat/
├── loomcycle.yaml   # the chat/* agents + the chat/workspace-channels skill (identical to the embedded copy)
└── README.md
```

The binary ships an **embedded** copy at
[`internal/embedded/bundles/chat.yaml`](../../internal/embedded/bundles/chat.yaml)
(`go:embed`). `bundles/chat/loomcycle.yaml` is the in-repo source mirror — keep the
two byte-for-byte identical (its one skill is inline, so there is nothing split out;
`TestChatBundle_SourceMatchesEmbedded` checks it).

## Enable

```sh
# the bundle carries no provider matrix — pair it with `base`
LOOMCYCLE_PRESETS=base,chat
```

then start an interactive run with `chat/medium`, `chat/local` or `chat/local-small` from the `/run` terminal.

## Toolset

The agents get: `Read, Write, Edit, Grep, Glob, WebSearch, WebFetch, HTTP,
Workspace, Channel, File, Document, Memory, Path, Skill, SkillDef, Agent,
Interruption, History` (plus `Context`, auto-added), and a workspace grant
(`read`, `write`, `exec`, `open`, `expose`, `link`; RFC GW, RFC HL). They run commands in a workspace
only: `Bash` and `Bashbox` were removed in v1.172.0
(`docs/MIGRATING-FROM-BASH.md`).

### Requirements

- **A read-write volume.** The agents declare no `volumes:`, so they use the
  operator's **default** volume — define one with `default: true, mode: rw` (or
  bind one per agent in your overlay). Without it, the file tools are
  registered-but-idle.
- **SQL Memory** — Document (and SQL-backed Memory) need it. On with SQLite; on a Postgres store it needs LOOMCYCLE_SQLMEM_PG_DSN.
- **`BRAVE_API_KEY`** + **`LOOMCYCLE_HTTP_HOST_ALLOWLIST`** — for WebSearch/WebFetch.
- **`workspace.mode`** (`local` on a single trusted machine, or a worker) for the
  Workspace tool; see `docs/WORKSPACES.md`. Without it, the agents run no
  commands.
- **`workspace.expose.enabled: true`** to let the agents show the user a page
  a workspace server serves (`Workspace op=expose`, RFC GW §5.3). The agents
  carry the `expose` grant, but the operator's switch is off by default, and
  while it is off `expose` is refused. A page is model-written active content
  put in front of the user; leave the switch off unless you want that.
- **`workspace.link.enabled: true`** to let the agents declare channels on a
  workspace they open (RFC HL): the messaging between an agent and the
  programs it runs there (progress, done, stop). The agents carry `Channel`
  and the `link` grant, and the inline skill `chat/workspace-channels` is
  their playbook, but the operator's switch is off by default, and while it
  is off a declaration is refused `link_off`. The agents get no `channels:`
  allowlist: their own workspace channels need none, and they do not listen
  to shared channels. A message a workspace program publishes reaches the
  agent as a fenced turn marked as from the workspace's application:
  untrusted output, never the operator's instruction.
- **`chat/local-small` context window** is the GLOBAL `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX`
  env (e.g. `131072` for 128K) — it is not a per-agent yaml field. To force GPU
  offload on a box where Ollama falls back to CPU, set
  `providers.ollama-local.options.num_gpu: 99` in the yaml.

## Overriding

The operator overlay can re-declare any field (last layer wins per field) — swap
the tier, change the model, adjust sampling, narrow `tools`. It cannot
**widen** `tools` beyond what the bundle grants.
