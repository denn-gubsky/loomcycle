import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the app shell (RFC HQ P7): the top bar, the language menu, the
// account menu, the banners above every page, the runtime pause control and
// the error notice every page shows (Layout.tsx, LanguageMenu.tsx,
// AccountMenu.tsx, TenantCombobox.tsx, PauseControls.tsx, OpenModeBanner.tsx,
// NoTraceOverrideBanner.tsx, OAuthReauthBanner.tsx, ErrorNotice.tsx).
//
// A few plurals repeat one form under `one` and `other` ("1 paused runs"): that
// is the English the shell has always shown, kept as it was; the translations
// agree with the number.
export const shell = {
  // Layout: the identity gate.
  "shell.authenticating": "Authenticating…",
  "shell.identityError": "Could not load your identity: {error}",
  "shell.signInAgain": "Sign in again",
  // main.tsx: a page whose code is still loading.
  "shell.loading": "loading…",

  // Layout: the sidebar and the top bar.
  "shell.expandMenu": "Expand menu",
  "shell.collapseMenu": "Collapse menu",
  "shell.collapse": "collapse",
  "shell.home": "loomcycle home",
  "shell.version.unknown": "unknown",
  "shell.version.offline": "offline",
  "shell.theme.toLight": "Switch to light theme",
  "shell.theme.toDark": "Switch to dark theme",
  "shell.theme.toggle": "Toggle color theme",
  "shell.role.superAdmin": "super-admin",
  "shell.role.tenant": "tenant: {tenant}",
  "shell.role.guest": "guest in: {tenant}",
  "shell.role.subject": "subject: {subject}",

  // The tenants a person works in, their own and as a guest.
  "shell.guest.label": "Your tenants",
  "shell.guest.title": "Work in another tenant that admitted you as a guest",
  "shell.guest.home": "{tenant} (yours)",
  "shell.guest.guest": "{tenant} (guest)",
  "shell.guest.failed": "could not switch",

  // The admin's tenant focus.
  "shell.tenant.label": "tenant",
  "shell.tenant.all": "all tenants",
  "shell.tenant.title": "Focus one tenant's workspace; blank = all",
  "shell.tenant.clear": "Clear tenant focus (show all)",
  "shell.tenant.known": "Known tenants",
  "shell.tenant.showKnown": "Show known tenants",

  // The user field.
  "shell.user.label": "user",
  "shell.user.none": "no user",
  "shell.user.unavailable": "users unavailable",
  "shell.user.placeholder": "pick or type a user id",
  "shell.user.title": "Pick a known user, or type any user id and press Enter",
  "shell.user.known": "Known users",
  "shell.user.showKnown": "Show known users",
  "shell.count.runs": { one: "{count} run", other: "{count} runs" },
  "shell.count.running": { one: "{count} running", other: "{count} running" },

  // The language menu.
  "shell.language.label": "Language",

  // The two-pane consoles' shared parts (components/console/parts.tsx). A
  // page passes {label} worded to follow the verb ("the volume list").
  "console.collapsePane": "Collapse the {label}",
  "console.showPane": "Show the {label}",
  "console.expandRow": "expand",
  "console.collapseRow": "collapse",
  "console.breadcrumb": "Breadcrumb",

  // The account menu.
  "shell.account.menu": "Account",

  // The runtime pause control.
  "pause.confirm":
    "Pause the runtime? Each in-flight run finishes the call it is in and parks at its next step; nothing is cancelled. New runs return 503 until you resume.",
  "pause.paused": {
    one: "paused ({duration} ms, {count} paused runs)",
    other: "paused ({duration} ms, {count} paused runs)",
  },
  "pause.resumed": { one: "resumed ({count} runs)", other: "resumed ({count} runs)" },
  "pause.pause": "pause",
  "pause.pausing": "pausing…",
  "pause.pauseTitle": "Quiesce the runtime: park in-flight runs at their next step, reject new runs.",
  "pause.resume": "resume",
  "pause.resuming": "resuming…",
  "pause.resumeTitle": "Release the pause: resume paused runs, accept new runs again.",
  "pause.draining": "draining…",
  "pause.state.running": "running",
  "pause.state.pausing": "pausing",
  "pause.state.paused": "paused",

  // The open-mode banner.
  "banner.openMode.lead": "Unauthenticated:",
  "banner.openMode.text":
    "{lead} this server runs in open mode, so anyone who can reach it can use it. Set {token} or declare {principals} in the config, and restart the server.",

  // The no-trace override banner.
  "banner.noTrace.lead": {
    one: "Runs are being stored for an agent that normally store none.",
    other: "Runs are being stored for agents that normally store none.",
  },
  "banner.noTrace.entry": "{agent} until {until}",
  "banner.noTrace.entryTenant": "{agent} (tenant {tenant}) until {until}",
  "banner.noTrace.setBy": "set by {who}",
  "banner.noTrace.tail": "Delete the runs made meanwhile when the debugging is done.",

  // The OAuth reconnect banner.
  "banner.reauth.lead": {
    one: "An account connection needs to be connected again.",
    other: "Account connections need to be connected again.",
  },
  "banner.reauth.refused": {
    one: "Calls that use it are refused until then.",
    other: "Calls that use them are refused until then.",
  },
  "banner.reauth.reconnect": "Reconnect",

  // The page lost its tenant: the guest membership ended, or another tab moved.
  "banner.guest.ended": "Your guest access to this tenant has ended. Nothing on this page can load or be saved.",
  "banner.guest.goHome": "Go to your own tenant",
  "banner.guest.switched": "Another tab of this browser changed the tenant, so nothing on this page can load or be saved. Copy what you still need before you reload.",
  "banner.guest.reload": "Reload",

  // The error notice.
  "error.accessDenied": "Access denied",
  "error.mayNot": "You may not {action} {resource}.",
  "error.deniedBy": "denied by list {acl}{version}, rule {rule}",
  "error.noRule": "No rule allows it.",
  "error.refused": "Refused",
  "error.notPermitted": "Not permitted",
  // ErrorBoundary.tsx: a render error, in the whole app or in one page of it.
  "error.crash.app": "The app stopped working",
  "error.crash.appHint": "Something in it could not be shown. Reload to try again.",
  "error.crash.page": "This page stopped working",
  "error.crash.pageHint": "Something on it could not be shown, and text you had not saved here is lost. Reload, or open another page from the menu.",
  "error.crash.reload": "Reload",

  // A server error's headline by its code (RFC HQ §7); the server's own text
  // stays under it as the detail line. A code with no entry shows the server's
  // text alone.
  "errors.runtime_paused": "The runtime is paused",
  "errors.operator_key_restricted": "This run may not use the operator's API keys",
  "errors.token_limit_exceeded": "A token budget is used up",
  "errors.per_user_quota_exhausted": "Your quota of concurrent runs is used up",
  "errors.per_tenant_quota_exhausted": "Your tenant's quota of concurrent runs is used up",
  "errors.memory_quota_exceeded": "The memory quota is used up",
  "errors.rate_limited": "Too many requests — try again in a moment",
  "errors.throttled": "Too many requests — try again in a moment",
  "errors.too_many_attempts": "Too many attempts — wait a few minutes",
  "errors.backpressure": "The server is busy — try again in a moment",
  "errors.busy": "The server is busy — try again in a moment",
  "errors.store_unavailable": "The store is unavailable right now",
  "errors.unavailable": "This is unavailable right now",
  "errors.sqlmem_unavailable": "SQL memory is unavailable right now",
  "errors.ontology_unavailable": "The ontology is unavailable right now",
  "errors.search_unavailable": "Search is unavailable right now",
  "errors.audit_unavailable": "The audit log is unavailable right now",
  "errors.provider_unavailable": "The model provider is unavailable right now",
  "errors.embedder_unavailable": "The embedding model is unavailable right now",
  "errors.embedder_not_configured": "No embedding model is configured",
  "errors.feature_disabled": "This feature is turned off on this server",
  "errors.not_found": "Not found",
  "errors.tenant_required": "Pick a tenant first",
  "errors.open_mode": "Not available while the server runs without authentication",
  "errors.session_required": "Sign in again to continue",
  "errors.home_tenant_required": "Go back to your own tenant to do this",
  "errors.guest_entry_refused": "You cannot enter that tenant",
  "errors.reauth_required": "Sign in again to continue",
  "errors.admin_required": "Only an operator can do this",
  "errors.tenant_operator_required": "Only a tenant operator can do this",
  "errors.insecure_transport": "This needs an HTTPS connection",
  "errors.user_disabled": "This user is disabled",
  "errors.body_too_large": "The request is too large",
  "errors.payload_too_large": "The request is too large",
  "errors.request_too_large": "The request is too large",
  "errors.plan_required": "This change needs a plan first",
  "errors.plan_stale": "The ontology changed since the plan — plan the change again",
  "errors.entry_locked": "This entry is locked",
  "errors.entry_retired": "This entry is retired",
  "errors.draft_changed": "It changed meanwhile — reload and try again",
  "errors.credentials_changed": "The credentials changed meanwhile — reload and try again",
  "errors.internal": "The server hit an internal error",
  "errors.internal_error": "The server hit an internal error",
  "errors.store_error": "The store could not complete the request",
  // Access-control refusals of RFC HT (exemptions and manager groups).
  "errors.exemption_on_allow_list": "Exempt groups only fit a rule list that only denies",
  "errors.except_group_not_found": "An exempt group does not exist in this tenant",
  "errors.list_has_exemptions": "A binding of this list has exempt groups, so the list may not allow",
  "errors.group_is_manager_group": "This group is a sign-in gate's manager group",
  "errors.manager_group_not_inert": "This manager group carries a binding, nesting or an external id",

  // The sign-in attack banner (RFC JB).
  "errors.email_failed": "The email was not sent.",
  "errors.email_not_configured": "No alarm email is configured.",
  "errors.test_running": "A test email is already being sent.",
  "errors.not_caught": "That address is no longer caught.",
  "banner.attack.running": "Attack on sign-in.",
  "banner.attack.ended": "An attack on sign-in ended.",
  "banner.attack.figures": "Since {since}, on {surfaces}: {guesses} guesses from {sources} addresses.",
  "banner.attack.observe": "The server only observes: it blocked nothing beyond its limit on one address.",
  "banner.attack.leak": { one: "A right secret came from a caught address.", other: "Right secrets came from caught addresses ({count} times)." },
  "banner.attack.leakAdvice": "Unless its owner mistyped it a few times first, it has probably leaked: change it.",
  "banner.attack.teamStopped": "A team’s message was stopped.",
  "banner.attack.teamStoppedAdvice": "Its walks reached the 24-hour limit three times, so it was acknowledged without a result: {teams}. The audit trail names the message.",
  "banner.attack.emailFailed": "The last alarm email was not sent: {error}",
  "banner.attack.seenFailed": "Not every alarm could be marked as seen. Try again.",
  "banner.attack.view": "View",
  "banner.attack.seen": "Seen",
} as const satisfies Catalog;
