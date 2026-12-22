# 9q. Channel listening (`channel_listen:`)

[All configuration pages](../CONFIGURATION.md)

Lets a run listen to a channel: the runtime reads the channel for the run and brings each message in as a turn of its own, and with `wake` a message starts a turn of a parked interactive run (RFC HL). The agent starts it with `Channel op=listen`; see the tools guide, "Listening (`listen` + `unlisten`)".

```yaml
channel_listen:
  enabled: true              # default false: every listen is refused (listen_off)
  max_wakes_per_minute: 20   # per run; default 20, at most 600
  max_per_run: 8             # channels one run listens to at once; default 8, at most 64

channels:
  app/events:   { scope: tenant }
  build/status: { scope: global }

agents:
  assistant:
    tools: [Channel]
    channels:
      listen: [app/events, build/*]   # the allowlist; matched like publish and subscribe
```

- **Off by default.** Off, nothing listens, whatever an agent lists, and runs behave as before. There is no environment variable: the yaml block is the only source. An unknown key in the block, or a bound out of range, fails the load.
- **`max_wakes_per_minute`** bounds the turns waking messages may start in one run each minute, since each is a model call. Over it, the messages wait in their channel and come with the run's next turn. A wake is also refused while the operator's, the run's tenant's or its user's hard token budget (`PUT /v1/_limits`) is used up. This check is made whatever `LOOMCYCLE_LIMITS_ENFORCE` says.
- **At most 100 wakes between two operator turns.** Once a run has taken 100 wakes since its operator's last message (a steer, a continue, a review ruling), further waking messages wait in their channel and come with the operator's next turn, which starts the count again. Wakes by a background child's end (`wake_on_child_end`, [§9c](environment-files.md#9c-environment-files--secrets-vs-config-envlocal--envinsecure) "Waking when a background child ends") count against the same 100. The bound is fixed; there is no key for it. The first hold is logged. Wakes also do not restart the run's idle window: `LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT` counts from the first park after the operator's last turn.
- **`max_per_run`** bounds the channels one run listens to at once; one more is refused with `limit`.
- **The agent's `channels.listen`** is an allowlist, separate from `publish` and `subscribe`: a channel there can start turns of the run. Its entries are checked at load as theirs are: a declared channel, or a `/*` prefix that matches one. It does not start listening by itself. A tenant member cannot grant it through an AgentDef, and a runtime-authored agent may be given only channels its author's run may listen to, or that the version it forks already held. It is part of the agent's `content_sha256`; an agent without it keeps its hash.
- **Who may listen:** a top-level run only, not a sub-agent or a team member, and not a run with a stateful context. `wake` matters only for a run started interactive (`interactive: true` on the run request): only such a run parks.
