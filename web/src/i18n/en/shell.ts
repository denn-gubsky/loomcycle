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
  "shell.role.subject": "subject: {subject}",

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
  "shell.language.betaMark": "beta",
  "shell.language.beta": "Translations are in beta: pages not translated yet show in English.",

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

  // The error notice.
  "error.accessDenied": "Access denied",
  "error.mayNot": "You may not {action} {resource}.",
  "error.deniedBy": "denied by list {acl}{version}, rule {rule}",
  "error.noRule": "No rule allows it.",
  "error.refused": "Refused",
  "error.notPermitted": "Not permitted",
} as const satisfies Catalog;
