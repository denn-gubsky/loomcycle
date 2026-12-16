import type { Catalog } from "@loomcycle/i18n/catalog";

// English for tenant and personal credentials (CredentialsPanel, MyCredentialsView,
// OAuthConnect, and the English of lib/cryptoKeys.ts and lib/oauthConnect.ts)
// (RFC HQ P8e). The section "OAuth" and the kind "OAuth" are a protocol name and
// stay in code, not here. The English keeps the straight quotes and apostrophes
// the page has always shown.
export const accessCredentials = {
  // The page.
  "access.credentials.title": "Credentials",
  "access.credentials.titleMine": "My Credentials",
  "access.credentials.subtitle": "encrypted credentials for this tenant — values are write-only",
  "access.credentials.subtitleMine": "your own encrypted tokens — private to you",
  "access.credentials.disabled":
    "The credential store is disabled. The operator must set {env} to enable encrypted credential storage.",
  "access.credentials.section.secret": "secrets",
  "access.credentials.section.crypto": "crypto keys",

  // The list.
  "access.credentials.count": { one: "{count} credential", other: "{count} credentials" },
  "access.credentials.reload": "Reload the credentials",
  "access.credentials.listPane": "credential list",
  "access.credentials.filter.placeholder": "filter by name…",
  "access.credentials.filter.label": "Filter credentials by name",
  "access.credentials.tree": "Credentials",
  "access.credentials.mark.expired": "expired",
  "access.credentials.none": "no credentials stored",
  "access.credentials.noMatch": "nothing matches the filter",
  "access.credentials.new": "+ New",
  "access.credentials.new.secret": "Store a secret",
  "access.credentials.new.key": "Crypto key",
  "access.credentials.add.secret": "+ Store a secret",
  "access.credentials.add.key": "+ Crypto key",

  // Deleting.
  "access.credentials.confirmDelete.crypto":
    'Delete the {scope} crypto key "{name}"? Its material is destroyed — anything still encrypted or signed with it can never be decrypted or verified again. (The server refuses while any version is unretired.)',
  "access.credentials.confirmDelete.oauth":
    'Delete the {scope} OAuth credential "{name}"? Its grant is revoked first, and anything referencing $oauth:{name} will stop resolving.',
  "access.credentials.confirmDelete.secret":
    'Delete the {scope} credential "{name}"? Anything referencing $cred:{name} will stop resolving.',
  "access.credentials.flash.deleted": 'deleted {scope} credential "{name}"',
  "access.credentials.flash.stored": 'stored {scope} credential "{name}"',

  // The help text.
  "access.credentials.about.oauth":
    "OAuth credentials hold a grant from another service, connected from here and referenced as {ref}; the runtime refreshes the token and binds it server-side.",
  "access.credentials.about.mine":
    "Your own encrypted API tokens (RFC AR). A stored secret is referenced elsewhere as {ref} — e.g. a per-user Slack or Telegram bot token an agent uses to publish to {your} channel — and the runtime binds it server-side, so the value is never shown again after you save it. These are private to your own subject; no one else, not even a tenant operator, can read them.",
  "access.credentials.about.your": "your",
  "access.credentials.about.tenant":
    "Encrypted API credentials for this tenant (RFC AR). A stored secret is referenced elsewhere as {ref} in an MCP server's env or headers, and the runtime binds it server-side — the value is never shown again after you save it. Naming one after a provider key env-var (e.g. {example1}, {example2}) overrides the operator's key for this tenant's runs (RFC AR / AX). {tenant} scope is shared across the tenant; {user} scope is private to your own subject (per-user tokens, e.g. a personal Telegram bot token).",
  "access.credentials.about.crypto":
    "A crypto key is used by agents through the Crypto tool to encrypt, sign or make one-time codes — it is never sent anywhere and its material is never shown, not even once. {generate} makes a key on the server that nobody ever sees; import existing material only when you must match a key that already exists elsewhere.",
  "access.credentials.about.generate": "Generate",

  // One credential.
  "access.credentials.flash.rotated": 'rotated "{name}" — a new current version',
  "access.credentials.flash.retired": '"{name}": versions below v{version} retired',
  "access.credentials.flash.versionDeleted": '"{name}": version {version} deleted',
  "access.credentials.confirmDeleteVersion":
    'Delete version {version} of the crypto key "{name}"? Its material is destroyed — anything still encrypted or signed with it can never be decrypted or verified again.',
  "access.credentials.replace.title": "Store a new value under this name (the old one is replaced)",
  "access.credentials.replace": "Replace value…",
  "access.credentials.rotate.title":
    "add a new current version, generated on the server; older versions keep decrypting until retired",
  "access.credentials.rotate": "Rotate",
  "access.credentials.delete": "Delete",
  "access.credentials.meta.reference": "reference",
  "access.credentials.meta.scope": "scope",
  "access.credentials.meta.kind": "kind",
  "access.credentials.meta.keyHeldBy": "key held by",
  "access.credentials.meta.sentTo": "sent to",
  "access.credentials.meta.username": "username",
  "access.credentials.meta.expired": "expired",
  "access.credentials.meta.expires": "expires",
  "access.credentials.meta.status": "status",
  "access.credentials.meta.created": "created",
  "access.credentials.meta.updated": "updated",
  "access.credentials.kind.crypto": "crypto key · {type}",
  "access.credentials.kind.secret": "secret",
  "access.credentials.sentTo.nowhere": "nowhere",
  "access.credentials.sentTo.anywhere": "anywhere it is referenced",
  "access.credentials.versions": "versions",
  "access.credentials.retireBelow": "retire versions below…",
  "access.credentials.retireBelow.label": "new min_version ({lo}–{hi})",
  "access.credentials.retireBelow.title": "new min_version, {lo}–{hi}: every version below it is retired",
  "access.credentials.retire": "Retire",
  "access.credentials.nothingToRetire":
    "Nothing to retire: only the current version is in use. Rotate first to add a newer version.",
  "access.credentials.warning": "Warning:",
  "access.credentials.warning.default":
    "Anything encrypted or signed with a retired version stops decrypting or verifying unless it is rewrapped to a newer version first. min_version can only be raised.",
  "access.credentials.retiredVersions": "retired versions",
  "access.credentials.noRetiredVersions": "no retired versions.",
  "access.credentials.deleteVersion.title": "destroy this retired version's material",
  "access.credentials.deleteVersion": "Delete v{version}",

  // lib/cryptoKeys.ts: the retire warning and the version summary.
  "access.credentials.retireWarning.one": "version {first}",
  "access.credentials.retireWarning.range": "versions {first}–{last}",
  "access.credentials.retireWarning.all":
    ' That is every version: "{name}" stops encrypting, signing and decrypting entirely until it is rotated, and can then be deleted.',
  "access.credentials.retireWarning":
    'This retires {which} of "{name}". Anything encrypted or signed with a retired version stops decrypting or verifying unless it is rewrapped to a newer version first.{all} min_version can only be raised — this cannot be undone.',
  "access.credentials.versionSummary.external": "held in {backend} · versions managed there",
  "access.credentials.versionSummary": "current v{current} · min v{min}",

  // Storing a secret.
  "access.credentials.newValueFor": "new value for {name}",
  "access.credentials.storeSecret": "store a secret",
  "access.credentials.field.name": "name",
  "access.credentials.field.example": "e.g. {example}",
  "access.credentials.field.value": "value — write-only, never shown again",
  "access.credentials.field.allowedUrls.title":
    "https URLs this value may be sent to, separated by commas. Type none for a value that is never sent anywhere. Left empty: no restriction, or the stored one is kept on a rotation. A restricted credential is used only where the destination is covered (an MCP server's or a hook's header, a remote peer, a git source), never as a provider key.",
  "access.credentials.field.allowedUrls": "allowed URLs (optional) — comma-separated https URLs, or none",
  "access.credentials.field.username.title":
    "The user name sent with the value where a destination takes one (HTTP basic auth for a git source). Left empty: none, or the stored one is kept on a rotation.",
  "access.credentials.field.username": "username (optional) — sent with the value, e.g. for a git source",
  "access.credentials.field.scope": "scope",
  "access.credentials.field.scope.title": "tenant = shared; user = your own subject",
  "access.credentials.scope.tenant": "tenant — shared across the tenant",
  "access.credentials.scope.user": "user — your own subject",
  "access.credentials.replacingHelp": "Left empty, the allowed URLs and username keep their stored values.",
  "access.credentials.storing": "Storing…",
  "access.credentials.replaceValue": "Replace value",
  "access.credentials.store": "Store",
  "access.credentials.cancel": "Cancel",

  // A new crypto key.
  "access.credentials.key.badExpiry": "expiry is not a valid date and time",
  "access.credentials.key.flash.imported": 'imported {scope} {type} crypto key "{name}"',
  "access.credentials.key.flash.generated": 'generated {scope} {type} crypto key "{name}"',
  "access.credentials.key.import": "import a key",
  "access.credentials.key.generate": "generate a key",
  "access.credentials.key.name": "key name",
  "access.credentials.key.type": "type — fixed for the key’s lifetime",
  "access.credentials.key.expiry": "expiry (optional) — left empty, the key does not expire",
  "access.credentials.key.expiry.label": "expiry (optional)",
  "access.credentials.key.material": "key material — write-only, never shown",
  "access.credentials.key.encoding": "encoding",
  "access.credentials.key.encoding.title":
    "how the material is written; default: base64 for symmetric keys, base32 for totp, pem for ed25519 / ecdsa-p256",
  "access.credentials.key.encoding.default": "default",
  "access.credentials.key.importing": "Importing…",
  "access.credentials.key.generating": "Generating…",
  "access.credentials.key.importKey": "Import key",
  "access.credentials.key.generateKey": "Generate key",
  "access.credentials.key.generateInstead": "Generate instead",
  "access.credentials.key.importExisting": "Import existing key…",
  "access.credentials.key.pill.title": "crypto key — its material is never shown",
  "access.credentials.key.expiredAt": "expired {date}",
  "access.credentials.key.expiresAt": "expires {date}",
  "access.credentials.key.chip.retired.title": "retired — no longer decrypts or verifies",
  "access.credentials.key.chip.current.title": "current — used for new data",
  "access.credentials.key.chip.live.title": "still decrypts and verifies",
  "access.credentials.key.chip.retired": "retired",
  "access.credentials.key.chip.current": "current",

  // OAuthConnect and lib/oauthConnect.ts.
  "access.credentials.oauth.confirmDisconnect":
    'Disconnect the {scope} OAuth credential "{name}"? Its grant is revoked at the authorization server, and anything naming $oauth:{name} stops working until it is connected again.',
  "access.credentials.oauth.for": "for {resource}",
  "access.credentials.oauth.connectedAs": "connected as {account}",
  "access.credentials.oauth.newCode": "Get a new code",
  "access.credentials.oauth.disconnect": "Disconnect",
  "access.credentials.oauth.reconnect": "Reconnect",
  "access.credentials.oauth.connect": "Connect account",
  "access.credentials.oauth.state.connected": "connected",
  "access.credentials.oauth.state.connected.title":
    "a grant is held; its access token is sent where the credential is named",
  "access.credentials.oauth.state.pending": "pending connect",
  "access.credentials.oauth.state.pending.title": "not connected yet, or a connect is waiting for approval",
  "access.credentials.oauth.state.needsReauth": "needs reauth",
  "access.credentials.oauth.state.needsReauth.title": "the grant was lost; its owner connects it again",
  "access.credentials.oauth.state.revoked": "disconnected",
  "access.credentials.oauth.state.revoked.title": "disconnected by its owner; connect it again to use it",
  "access.credentials.oauth.state.unknown": "unknown",
  "access.credentials.oauth.state.unknown.title": "the server reported no state",
  "access.credentials.oauth.codeHint": "Codes last 5 minutes; use the newest.",
  "access.credentials.oauth.starting": "asking the authorization server for a code…",
  "access.credentials.oauth.approve": "Approve this code to connect",
  "access.credentials.oauth.copied": "copied ✓",
  "access.credentials.oauth.copy": "copy code",
  "access.credentials.oauth.openPage": "open sign-in page",
  "access.credentials.oauth.opens": "Opens {uri}, enter the code and approve. Waiting for the approval…",
  "access.credentials.oauth.open": "Open {uri}, enter the code and approve. Waiting for the approval…",
  "access.credentials.oauth.connectedAsDone": "Connected as {account}.",
  "access.credentials.oauth.connected": "Connected.",
  "access.credentials.oauth.expired": "The code expired before it was approved.",
  "access.credentials.oauth.failed": "Not connected: {reason}",
  "access.credentials.oauth.refused": "the authorization server refused the connect",
  "access.credentials.oauth.disconnectedWhileWaiting": "the credential was disconnected while the code was waiting",
  "access.credentials.meta.lendTo": "lent to",
  "access.credentials.lends.title": "Credentials placed for an agent",
  "access.credentials.lends.about": "A credential you placed for an agent can be lent to the child agents it starts in a run with no person behind it (a webhook's or a schedule's), within its spawn list. Change the list here without the value; only you, its placer, may.",
  "access.credentials.lends.agent": "Agent",
  "access.credentials.lends.load": "Show",
  "access.credentials.lends.none": "You placed no credential for {agent}.",
  "access.credentials.lends.lendTo": "Lent to",
  "access.credentials.lends.lendToFor": "Child agents {name} is lent to",
  "access.credentials.lends.nobody": "no one (names or /-globs, comma-separated)",
  "access.credentials.lends.save": "Save",
  "access.credentials.lends.saved": "{name}: lend updated.",
} as const satisfies Catalog;
