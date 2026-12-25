import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the Integrations edit modal (RFC HQ P9a): components/IntegrationEditModal.tsx,
// the create / fork form of the five families (webhook, A2A server card, A2A
// agent, memory backend, document source), its local validation and the
// server refusals it rewords.
//
// Field keys (auth.secret, dedup_key, tenancy_strategy.kind…), wire values
// (spawn, hmac, inprocess, proposed…) and example values stay in English: they
// are what the definition is written in, so they are placeholders here or
// marked i18n-allow in the component.
export const integrationEdit = {
  // The dialog.
  "integrations.edit.title.create.webhook": "Create webhook",
  "integrations.edit.title.create.a2a-server-card": "Create A2A server card",
  "integrations.edit.title.create.a2a-agent": "Create A2A agent",
  "integrations.edit.title.create.memory-backend": "Create memory backend",
  "integrations.edit.title.create.document-source": "Create document source",
  "integrations.edit.title.fork.webhook": "Edit (fork) webhook",
  "integrations.edit.title.fork.a2a-server-card": "Edit (fork) A2A server card",
  "integrations.edit.title.fork.a2a-agent": "Edit (fork) A2A agent",
  "integrations.edit.title.fork.memory-backend": "Edit (fork) memory backend",
  "integrations.edit.title.fork.document-source": "Edit (fork) document source",
  "integrations.edit.bootstrapTitle":
    "The first fork of a yaml-static entry auto-bootstraps a v1 lineage root from cfg before attaching this fork as v2.",
  "integrations.edit.bootstrap": "— forks from yaml",
  "integrations.edit.name": "name",
  "integrations.edit.description": "description",
  "integrations.edit.descriptionPlaceholder": "short summary",
  "integrations.edit.promote": "Promote immediately (set as active version)",
  "integrations.edit.cancel": "Cancel",
  "integrations.edit.saving": "Saving…",
  "integrations.edit.create": "Create",
  "integrations.edit.saveFork": "Save fork",
  "integrations.edit.nameRequired": "Name is required.",
  "integrations.edit.exists": "An entry named \"{name}\" already exists. Use Edit (fork) on its row instead.",

  // Shared by the families' forms.
  "integrations.edit.none": "(none)",
  "integrations.edit.default": "(default)",
  "integrations.edit.optional": "optional",
  "integrations.edit.optionalParen": "(optional)",
  "integrations.edit.unset": "0 = unset",
  "integrations.edit.remove": "remove",
  "integrations.edit.addRow": "+ add row",
  "integrations.edit.commaSeparated": "{key} (comma-separated)",
  "integrations.edit.apiKeyEnvHint":
    "— env-var NAME of the peer bearer (LOOMCYCLE_-prefixed or a known key; never a secret value)",
  "integrations.edit.envPatternHint": "— must contain {token} if set",
  "integrations.edit.baseUrlInvalid": "config.base_url must be a valid http(s) URL with a host.",
  "integrations.edit.baseUrlNotHttp": "config.base_url must be an http(s) URL with a host.",
  "integrations.edit.envPatternToken": "tenancy_strategy.env_pattern must contain {token}.",

  // The webhook form.
  "integrations.edit.wh.enabled": "enabled",
  "integrations.edit.wh.enabledHint":
    "— an overlay can only turn this ON. To disable an already-enabled webhook, edit its yaml (a fork with this unchecked won't disable it).",
  "integrations.edit.wh.delivery": "delivery",
  "integrations.edit.wh.delivery.spawn": "{value} (run an agent)",
  "integrations.edit.wh.delivery.channel": "{value} (publish)",
  "integrations.edit.wh.delivery.team": "{value} (start a team walk)",
  "integrations.edit.wh.delivery.sync": "{value} (sync a bound document)",
  "integrations.edit.wh.syncScope": "scope",
  "integrations.edit.wh.syncDocument": "document id",
  "integrations.edit.wh.syncUnderPath": "or folder",
  "integrations.edit.wh.syncUnderPathPlaceholder": "/kb/handbook (a bound folder)",
  "integrations.edit.wh.syncDirection": "direction",
  "integrations.edit.wh.syncDirectionBinding": "the binding's",
  "integrations.edit.wh.agent": "agent",
  "integrations.edit.wh.agentPlaceholder": "agent name to spawn on delivery",
  "integrations.edit.wh.channel": "channel",
  "integrations.edit.wh.channelPlaceholder": "channel name to publish to",
  "integrations.edit.wh.team": "team",
  "integrations.edit.wh.teamPlaceholder": "team whose walk a delivery starts",
  "integrations.edit.wh.varsHint": "team variable → JSONPath into the body",
  "integrations.edit.wh.provider": "provider",
  "integrations.edit.wh.providerHint": "— a forge preset: headers, auth kind, event shapes",
  "integrations.edit.wh.events": "events",
  "integrations.edit.wh.eventsHint": "— comma-separated; empty = every delivery",
  "integrations.edit.wh.providerDefault": "(provider default)",
  "integrations.edit.wh.secret": "secret",
  "integrations.edit.wh.secretStored": "stored credential ({key})",
  "integrations.edit.wh.secretEnv": "env var",
  "integrations.edit.wh.secretHint":
    "— a tenant credential, \"{ref}\"; store it with allowed_urls: [] so it is never sent",
  "integrations.edit.wh.previousSecretHint": "— while rotating; either secret is accepted",
  "integrations.edit.wh.signingSecretEnvHint": "— env var holding the HMAC secret (NAME only, e.g. LOOMCYCLE_WH_SECRET)",
  "integrations.edit.wh.bearerTokenEnvHint": "— env var NAME holding the expected token",
  "integrations.edit.wh.algorithm": "algorithm",
  "integrations.edit.wh.algorithmPlaceholder": "sha256 (only sha256 is implemented)",
  "integrations.edit.wh.signatureHeader": "signature header",
  "integrations.edit.wh.providersHeader": "(the provider's)",
  "integrations.edit.wh.userBearerHint": "— the run's {field}: a tenant credential, \"{ref}\"",
  "integrations.edit.wh.userTierPlaceholder": "pins the run's tier",
  "integrations.edit.wh.knownUserHint": "— refuses a delivery whose user_id is not an active user of the tenant",
  "integrations.edit.wh.dedupHint": "— JSONPaths, one per line, whose values name one event",
  "integrations.edit.wh.dedupTtlPlaceholder": "604800 (7 days)",
  "integrations.edit.wh.filters": "filters (JSON)",
  "integrations.edit.wh.filtersHint": "— {shape}; a fork replaces the list",
  "integrations.edit.wh.eventShapesHint": "— event → rules, for an event the provider has no shape for",
  "integrations.edit.wh.credentialsHint": "map credential ref → env var NAME (value is the env name, not a secret)",
  "integrations.edit.wh.payloadHint": "map target field → JSONPath into the inbound payload",

  // The webhook form's checks.
  "integrations.edit.wh.err.spawnAgent": "delivery=spawn requires an agent.",
  "integrations.edit.wh.err.channelChannel": "delivery=channel requires a channel.",
  "integrations.edit.wh.err.channelCredentials":
    "delivery=channel forbids user_credentials_from_env (channel mode has no run identity).",
  "integrations.edit.wh.err.teamTeam": "delivery=team requires a team.",
  "integrations.edit.wh.err.syncTarget": "delivery=sync needs a document id or a folder, exactly one.",
  "integrations.edit.wh.err.syncPayloadMapping": "delivery=sync takes no payload_mapping: its target is the definition's alone.",
  "integrations.edit.wh.err.event": "events: \"{event}\" is not an event name.",
  "integrations.edit.wh.err.secret": "auth.secret must be a stored credential written \"{ref}\".",
  "integrations.edit.wh.err.previousSecret": "auth.previous_secret must be written \"{ref}\".",
  "integrations.edit.wh.err.hmacEnv": "auth.kind=hmac requires auth.signing_secret_env (or a stored secret).",
  "integrations.edit.wh.err.envName": "{field} \"{value}\" is not a valid env-var name ([A-Z][A-Z0-9_]*).",
  "integrations.edit.wh.err.bearerEnv": "auth.kind=bearer requires auth.bearer_token_env (or a stored secret).",
  "integrations.edit.wh.err.algorithm": "auth.algorithm \"{value}\" unsupported (only sha256 is implemented).",
  "integrations.edit.wh.err.userBearerDelivery": "user_bearer authorizes a run: delivery channel and team refuse it.",
  "integrations.edit.wh.err.userBearerRef": "user_bearer must be a stored credential written \"{ref}\".",
  "integrations.edit.wh.err.ttlWhole": "dedup_ttl_seconds must be a whole number of seconds.",
  "integrations.edit.wh.err.ttlMax": "dedup_ttl_seconds is at most 7776000 (90 days).",
  "integrations.edit.wh.err.ttlKey": "dedup_ttl_seconds needs a dedup_key.",
  "integrations.edit.wh.err.filtersJson": "filters is not JSON: {error}",
  "integrations.edit.wh.err.filtersList": "filters must be a JSON list.",
  "integrations.edit.wh.err.shapesJson": "event_shapes is not JSON: {error}",
  "integrations.edit.wh.err.shapesObject": "event_shapes must be a JSON object of event → list of rules.",
  "integrations.edit.wh.err.shapesRules": "event_shapes[\"{event}\"] must be a list of rule strings.",
  "integrations.edit.wh.err.credentialEnv": "user_credentials_from_env[\"{key}\"] = \"{value}\" is not a valid env-var name.",
  "integrations.edit.wh.err.syncTimeout": "sync_response.timeout_ms must be in (0, 60000] when sync_response.enabled.",

  // The A2A server card form.
  "integrations.edit.sc.capabilities": "capabilities",
  "integrations.edit.sc.exposedAgents": "{key} (at least one)",
  "integrations.edit.sc.addAgent": "+ add agent",
  "integrations.edit.sc.tagsPlaceholder": "tags (comma-separated)",
  "integrations.edit.sc.removeAgentTitle": "remove agent",
  "integrations.edit.sc.removeAgent": "× remove",
  "integrations.edit.sc.addScheme": "+ add scheme",
  "integrations.edit.sc.schemePlaceholder": "scheme (e.g. bearer)",
  "integrations.edit.sc.signKeyHint": "— env var NAME of the signing key (optional)",
  "integrations.edit.sc.err.exposed": "exposed_agents: at least one agent with an agent_name is required.",
  "integrations.edit.sc.err.signKey": "sign_with_key_env \"{value}\" is not a valid env-var name.",

  // The A2A agent (peer) form.
  "integrations.edit.a2a.reachability": "reachability",
  "integrations.edit.a2a.addSkill": "+ add skill",
  "integrations.edit.a2a.skillIdPlaceholder": "skill id",
  "integrations.edit.a2a.required": "required",
  "integrations.edit.a2a.err.cardUrlRequired": "agent_card_url is required.",
  "integrations.edit.a2a.err.cardUrlInvalid": "agent_card_url must be a valid http(s) URL.",
  "integrations.edit.a2a.err.endpointRequired": "endpoint is required.",
  "integrations.edit.a2a.err.endpointInvalid": "endpoint must be a valid http(s) URL.",

  // The memory backend form.
  "integrations.edit.mb.kind": "kind",
  "integrations.edit.mb.remote": "{value} (peer loomcycle)",
  "integrations.edit.mb.prefixPatternHint": "— MUST contain {token}",
  "integrations.edit.mb.err.baseUrlRequired": "kind=remote requires config.base_url (the peer loomcycle).",
  "integrations.edit.mb.err.sharedPrefixRemote":
    "shared_key_with_prefix is not supported for kind=remote (the peer search API has no key-prefix param); use key_per_tenant.",
  "integrations.edit.mb.err.prefixToken":
    "tenancy_strategy.prefix_pattern must contain {token} (the prefix is the only tenant-isolation mechanism).",

  // The document source form.
  "integrations.edit.ds.trust": "trust",
  "integrations.edit.ds.trustHint":
    "— {proposed}: a pull files the peer's statements for review here; {asserted}: they hold as the peer asserts them",
  "integrations.edit.ds.proposedDefault": "{value} (default)",
  "integrations.edit.ds.err.baseUrlRequired": "config.base_url is required (the peer loomcycle).",

  // The server's refusals, reworded.
  "integrations.edit.server.static": "An entry with this name is defined in yaml. Pick a different name.",
  "integrations.edit.server.noVersion": "No existing version found for this name. Use Create instead of Edit.",
  "integrations.edit.server.noStore": "Substrate is not configured. Set up a store backend in loomcycle.yaml.",
  "integrations.edit.server.noConfig": "Substrate is not configured. Operator's root config is missing.",
} as const satisfies Catalog;
