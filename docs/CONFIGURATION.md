# Configuration

This page lists the configuration guides in [`configuration/`](configuration/). The start pages get an instance running; the rest document every setting. Describe a new setting on the page it belongs to, not here.

| You want to | Read |
|---|---|
| Run loomcycle for yourself, on one machine | [Start: personal profile](configuration/start-personal.md) |
| Run a shared installation | [Start: server profile](configuration/start-server.md) |
| Know whether a setting is an environment variable or a yaml key | [Where each setting lives](configuration/where-settings-live.md#where-each-setting-lives) |
| Know which value applies when a setting is given twice | [When a setting is in both the environment and the yaml](configuration/where-settings-live.md#when-a-setting-is-in-both-the-environment-and-the-yaml) |
| Know which file holds your secrets | [The secrets file](configuration/where-settings-live.md#the-secrets-file) |
| Back up a deployment, restore it, or go back after an upgrade | [`BACKUP.md`](BACKUP.md) |
| Upgrade from a release that read more environment variables | [`SETTINGS_MIGRATION.md`](SETTINGS_MIGRATION.md) |

Four terms are used with one meaning throughout:

- A **preset** is a named stack of yaml config built into the binary. `loomcycle presets` lists the presets, and `loomcycle presets show <name>` prints one.
- A **profile** is one of the two presets that stand for a whole installation: `personal` and `server`. Each has a start page and a directory of ready files under [`examples/profiles/`](../examples/profiles/).
- A **plane** is one of the two places a setting can live: the environment, or the yaml config.
- **The secrets file** is the environment file that holds your secrets. Its name depends on how you installed loomcycle; [The secrets file](configuration/where-settings-live.md#the-secrets-file) lists the names.

## Start here

| Page | What it covers | Was section |
|---|---|---|
| <a id="start-personal-profile"></a>[Start: personal profile](configuration/start-personal.md) | Run loomcycle for yourself, on one machine. |  |
| <a id="start-server-profile"></a>[Start: server profile](configuration/start-server.md) | Run a shared installation. |  |
| <a id="where-each-setting-lives"></a><a id="when-a-setting-is-in-both-the-environment-and-the-yaml"></a><a id="the-secrets-file"></a>[Where each setting lives](configuration/where-settings-live.md) | Environment or yaml, which one wins, and which file holds your secrets. |  |
| <a id="9c-environment-files--secrets-vs-config-envlocal--envinsecure"></a>[Environment files](configuration/environment-files.md) | `.env.local` for secrets, `.env.insecure` for the rest. | 9c |
| <a id="9e-config-layering--stacking-multiple-config-files-rfc-an"></a>[Config layering](configuration/config-layering.md) | Stack several config files. | 9e |
| <a id="9f-embedded-presets--bundles-rfc-aq"></a>[Embedded presets and bundles](configuration/presets-and-bundles.md) | The config built into the binary. | 9f |
| <a id="9-validation--verification"></a>[Validation and reload](configuration/validation-and-reload.md) | Check a config, inspect routing, reload without a restart, `GET /v1/config`. | 9 |
| <a id="9l-environment-variable-reference--knobs-not-covered-above"></a><a id="mcp"></a>[Environment variable reference](configuration/environment-reference.md) | Variables no other page covers, and the fixed limits. | 9l |

## Models and providers

| Page | What it covers | Was section |
|---|---|---|
| <a id="0-why-this-doc-exists"></a><a id="1-the-four-resolution-axes-overview"></a><a id="2-resolution-precedence--decision-tree"></a><a id="3-pattern-1--single-provider-model-tiers--model-aliases"></a><a id="4-pattern-2--multiple-providers-model-tiers--model-names"></a><a id="5-pattern-3--single-provider-multiple-user-tiers"></a><a id="6-pattern-4--multiple-providers--multiple-user-tiers-production-grade"></a><a id="8-conflict-resolution--what-wins-when"></a>[Model routing](configuration/model-routing.md) | Tiers, aliases, user tiers, fallbacks, and what wins when they disagree. | 0, 1, 2, 3, 4, 5, 6, 8 |
| [Changing models without a restart](configuration/tenant-models.md) | Aliases, tiers, user tiers and prices changed over the API, for the deployment or one tenant. |  |
| <a id="6c-config-driven-providers--add-a-3rd-party-or-self-hosted-provider"></a>[Config-driven providers](configuration/custom-providers.md) | Add a third-party or self-hosted provider. | 6c |
| <a id="6b-local-models-ollama--configuring--slow-model-advice"></a>[Local models (Ollama)](configuration/local-models.md) | Context window, timeouts and advice for slow models. | 6b |
| <a id="history_preload--a-new-chat-starts-with-recent-history"></a>[Context and compaction](configuration/context-and-compaction.md) | What a long run keeps in its context, and what it drops. |  |
| [Prompt caching](configuration/prompt-caching.md) | Caching the conversation, and how cached tokens are priced. |  |
| <a id="9g-model-kinds-and-the-decision-block"></a>[Model kinds and decision models](configuration/model-kinds.md) | Chat, decision and embedding models; the `decision:` block. | 9g |
| <a id="9h-transcription--ocr-and-speech-to-text"></a>[Transcription](configuration/transcription.md) | OCR and speech-to-text. | 9h |
| <a id="9i-speech--text-to-speech"></a>[Speech](configuration/speech.md) | Text-to-speech. | 9i |
| <a id="9r-generated-media--pictures-media"></a>[Generated media](configuration/generated-media.md) | Pictures, vector drawings, sounds and music (`media:`). | 9r |

## Agents and teams

| Page | What it covers | Was section |
|---|---|---|
| <a id="7-agent-md-frontmatter-reference"></a>[Agent `.md` frontmatter](configuration/agent-frontmatter.md) | Every field of an agent file, and system-prompt placeholders. | 7 |
| <a id="suggested-next-message"></a>[Suggested next message](configuration/suggested-next-message.md) | Offer the user a next message after a turn. |  |
| <a id="9o-teams-in-the-configuration-teams"></a>[Teams](configuration/teams.md) | Teams in yaml, watching a walk, armed subscriptions. | 9o |
| <a id="9q-channel-listening-channel_listen"></a>[Channel listening](configuration/channel-listening.md) | `channel_listen:` | 9q |
| [Outbound webhooks](configuration/outbound-webhooks.md) | `outbound_webhooks:` | 9s |

## Access and sign-in

| Page | What it covers | Was section |
|---|---|---|
| <a id="9b-multi-tenant-authentication-rfc-l"></a><a id="who-acts-as-the-operator--the-four-caller-tiers"></a><a id="token-pepper"></a>[Operator tokens and scopes](configuration/operator-tokens.md) | Per-person tokens, the scope catalog, the four caller tiers. | 9b |
| [Limiting tokens and agents](configuration/token-limits.md) | Restrict a token to agents, settings, a rate or a budget. |  |
| <a id="config-declared-access-control-rfc-ey"></a><a id="one-subtree-for-one-group-except_groups-rfc-ht"></a><a id="which-agents-a-run-may-spawn-spawn-agent"></a><a id="managing-groups-acl-lists-and-bindings"></a>[Access control](configuration/access-control.md) | Rule lists, groups and bindings (RFC EY). |  |
| [Declared principals](configuration/declared-principals.md) | Static logins in yaml. |  |
| <a id="web-ui-sign-in--sessions-authmode-and-gates-rfc-fa"></a><a id="header-and-aws-iam-gates--kind-header-kind-awsiam-rfc-fa-p3"></a><a id="strict-mode-personal-tokens-only-from-a-gate--authstrictuser_tokens-rfc-fa-4"></a>[Web UI sign-in](configuration/web-ui-sign-in.md) | Sessions, `auth.mode`, and the OIDC, OAuth, header, AWS IAM, passkey and SCIM gates. |  |
| <a id="groups-a-website-may-give--manager_groups-rfc-ht"></a>[Password gate](configuration/password-gate.md) | `kind: password`, invites and resets. |  |
| <a id="external-gate--kind-external-rfc-fa-p4"></a>[External gate](configuration/external-gate.md) | `kind: external`: your own site signs people in. |  |
| <a id="app-sign-in--authclients-and-clientdef-rfc-fl"></a>[App sign-in](configuration/app-sign-in.md) | `auth.clients` and ClientDef. |  |
| [Guests](configuration/guests.md) | A user of another tenant works in yours. |  |
| [Gate invitations](configuration/gate-invitations.md) | Invite a person to an OIDC gate by address. |  |
| [One gate for several tenants](configuration/gate-tenants.md) | Send each person to the right tenant from one sign-in button. |  |
| [Auth guard](configuration/auth-guard.md) | Spot guessing spread over many addresses: `auth.guard`. |  |

## Files and workers

| Page | What it covers | Was section |
|---|---|---|
| <a id="9d-filesystem-volumes--per-agent-rorw-scopes-rfc-ah"></a>[Filesystem volumes](configuration/volumes.md) | Per-agent read-only and read-write directories. | 9d, 9d.1, 9d.2, 9d.2.1, 9d.3, 9d.4 |
| <a id="putting-a-file-into-a-runs-inbox"></a><a id="a-chats-inbox"></a><a id="downloading-a-file-of-a-volume"></a>[Run inbox and file downloads](configuration/run-inbox.md) | Files that tools return, and files a client puts in or takes out. | 9d.2.3 |
| <a id="9n-conversion-workers-conversion"></a>[Conversion workers](configuration/conversion-workers.md) | `conversion:` | 9n |
| <a id="workspace-workers-workspace"></a><a id="workspace-programs-calling-loomcycle-workspaceapp-rfc-io"></a>[Workspace workers](configuration/workspace-workers.md) | `workspace:`, shown pages, and programs that call loomcycle. |  |
| [FluidUI surfaces](configuration/fluidui-surfaces.md) | `workspace.surface` |  |

## Memory and data

| Page | What it covers | Was section |
|---|---|---|
| <a id="9j-memory-search--the-word-legs-language-memoryfulltext"></a><a id="9k-document-projection--the-3d-chunk-map-memoryprojection"></a><a id="9p-taxonomy-node-statistics-memorynode_stats"></a>[Memory and document maps](configuration/memory.md) | Search language, the 3D map, taxonomy statistics. | 9j, 9k, 9p |
| <a id="9m-retention--what-is-deleted-with-age-retention"></a>[Retention](configuration/retention.md) | What is deleted with age, and deleted documents. | 9m |
| [Deleting and not keeping runs](configuration/run-privacy.md) | Delete a run tree; runs that leave no trace. |  |

## Operations

| Page | What it covers | Was section |
|---|---|---|
| <a id="tenant-telemetry-export"></a>[Observability](configuration/observability.md) | Tracing, metrics and tenant telemetry export. |  |
| <a id="audit-trail"></a>[Audit trail](configuration/audit-trail.md) | The tamper-evident record of who did what. |  |
| <a id="10-cross-references"></a><a id="11-code-path-index"></a>[Cross-references and code index](configuration/references.md) | Related guides, and where the code is. | 10, 11 |

Text elsewhere that names a section, such as "CONFIGURATION.md §9c", means the page with that number in the last column.
