import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the operator-token manager (TokenManager) (RFC HQ P8e).
//
// The tokens count used one form for 1 and many ("1 tokens" never showed: it
// read "token" / "tokens"); the plurals below keep those words.
export const accessTokens = {
  "access.tokens.title": "Tokens",
  "access.tokens.adminOnly": "operator tokens — admin only",
  "access.tokens.count": { one: "{count} token", other: "{count} tokens" },
  "access.tokens.reload": "Reload the tokens",
  "access.tokens.new": "+ New",
  "access.tokens.newTitle": "Generate a token",
  "access.tokens.newToken": "+ New token",
  "access.tokens.listLabel": "token list",
  "access.tokens.filterPlaceholder": "filter by name, tenant or subject…",
  "access.tokens.filterLabel": "Filter tokens by name, tenant or subject",
  "access.tokens.loading": "loading…",
  "access.tokens.treeLabel": "Tokens",
  "access.tokens.shared": "(shared)",
  "access.tokens.tenantTitle": "tenant {tenant}",
  "access.tokens.rowTitle": "{name} — subject {subject}",
  "access.tokens.rowTitleRetired": "{name} — subject {subject} — retired",
  "access.tokens.retired": "retired",
  "access.tokens.active": "active",
  "access.tokens.versions": {
    one: "{count} version",
    other: "{count} versions",
  },
  "access.tokens.empty": "no tokens minted yet",
  "access.tokens.noMatch": "nothing matches the filter",
  "access.tokens.confirmRotate":
    'Rotate token "{name}" of tenant "{tenant}"? The current secret keeps working during the grace window, then stops. A fresh secret is shown once.',
  "access.tokens.confirmRetire":
    'Retire token "{name}" of tenant "{tenant}"? Its secret stops authenticating immediately. This cannot be undone (mint a new token to replace it).',
  "access.tokens.rotate": "Rotate",
  "access.tokens.rotateTitle":
    "Mint a fresh secret; the current one keeps working during the grace window",
  "access.tokens.retire": "Retire",
  "access.tokens.retireTitle": "Stop the secret authenticating now",
  "access.tokens.meta.name": "name",
  "access.tokens.meta.tenant": "tenant",
  "access.tokens.meta.subject": "subject",
  "access.tokens.meta.status": "status",
  "access.tokens.meta.versions": "versions",
  "access.tokens.meta.currentDefId": "current def id",
  "access.tokens.meta.updated": "updated",
  "access.tokens.retiredHelp":
    "This token is retired: its secret no longer authenticates. Mint a new one to replace it.",
  "access.tokens.tenantSummary": {
    one: "{count} token in this tenant, {active} active.",
    other: "{count} tokens in this tenant, {active} active.",
  },
  "access.tokens.about.mint":
    "Mint per-principal bearer tokens (RFC L). Each binds an authoritative {tenant} + {subject} + scopes. A {substrateTenant} token gives a downstream service full power within its own tenant. The secret is shown {once} and never retrievable again.",
  "access.tokens.about.once": "once",
  "access.tokens.about.adminCliOnly": "Admin tokens are CLI-only.",
  "access.tokens.about.admin":
    "{adminCliOnly} The UI cannot mint a {substrateAdmin} token on purpose: doing so disables the {authToken} login (the no-lockout migration gate) and the show-once secret is lost in the logout — a guaranteed lockout. Create admin tokens from the CLI, which prints the new token so you keep access: {command}.",

  // The reveal box of a minted or rotated secret.
  "access.tokens.reveal.newFor": "New token for “{name}”",
  "access.tokens.reveal.copy": "copy",
  "access.tokens.reveal.copied": "copied ✓",
  "access.tokens.reveal.dismiss": "dismiss",
  "access.tokens.reveal.meta":
    "tenant {tenant} · subject {subject} · scopes {scopes}",

  // The mint form.
  "access.tokens.form.newCrumb": "new token",
  "access.tokens.form.name": "name",
  "access.tokens.form.tenant": "tenant",
  "access.tokens.form.subject": "subject",
  "access.tokens.form.optional": "(optional)",
  "access.tokens.form.pattern": "letters, digits, _ and - (1–64 chars)",
  "access.tokens.form.scopes": "scopes",
  "access.tokens.form.operatorKey":
    "{operatorKey} lets the token spend the operator's provider API keys. It only bites when the deployment runs {restriction}: omit it on a granular token to force that tenant to bring its own key (an RFC AR credential).",
  "access.tokens.form.sharedWorker": "shared worker",
  "access.tokens.form.sharedWorkerHint":
    "— serves every tenant, not only this token's",
  "access.tokens.form.required": "name and tenant are required",
  "access.tokens.form.scopeRequired": "select at least one scope",
  "access.tokens.form.working": "Working…",
  "access.tokens.form.generate": "Generate token",
  "access.tokens.form.cancel": "Cancel",
} as const satisfies Catalog;
