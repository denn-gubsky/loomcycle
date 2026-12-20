import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the users page (UsersView, pages/users/*) (RFC HQ P8e).
//
// The users count and the activity label used one form for 1 and many where
// noted below; the old English is kept under both `one` and `other` there.
export const accessUsers = {
  "access.users.title": "Users",
  "access.users.count": { one: "{count} user", other: "{count} users" },
  "access.users.reload": "Reload the users",
  "access.users.new": "+ New",
  "access.users.newTitle": "Register a new user",
  "access.users.newUser": "+ New user",
  "access.users.listLabel": "user list",
  "access.users.filterPlaceholder": "filter by subject or name…",
  "access.users.filterLabel": "Filter users by subject or display name",
  "access.users.treeLabel": "Users",
  "access.users.isolated": "isolated",
  "access.users.empty": "no users yet",
  "access.users.noMatch": "nothing matches the filter",
  "access.users.about":
    "Tenant-owned member identities and their bearer tokens. Each user’s {accessMode} is the collaboration dial — {tenant} (full whole-tenant member) or {isolated} (sandboxed to their own scope). Minting a token derives its scopes from that dial; the secret is shown {once}.",
  "access.users.once": "once",

  // The activity label of a user row.
  "access.users.activity.running": {
    one: "{count} running",
    other: "{count} running",
  },
  "access.users.activity.runs": { one: "{count} run", other: "{count} runs" },

  // The sections of the list (pages/users/model.ts SECTIONS).
  "access.users.section.pending": "pending",
  "access.users.section.pending.about":
    "Signed up and waiting for an operator to approve them.",
  "access.users.section.active": "active",
  "access.users.section.active.about":
    "Registered members who can sign in and use their tokens.",
  "access.users.section.disabled": "disabled",
  "access.users.section.disabled.about":
    "Registered members turned off: no sign-in, no new tokens.",
  "access.users.section.erased": "erased",
  "access.users.section.erased.about":
    "Tombstones of an erased subject: never re-enabled, edited or deleted.",
  "access.users.section.unregistered": "seen in runs",
  "access.users.section.unregistered.about":
    "Subjects that ran agents without a user record. Register one to manage it here.",

  // The new-user form.
  "access.users.form.newCrumb": "new user",
  "access.users.form.subject": "subject (user id)",
  "access.users.form.displayNameOptional": "display name (optional)",
  "access.users.form.displayName": "display name",
  "access.users.form.accessMode": "access mode",
  "access.users.form.status": "status",
  "access.users.form.subjectRequired": "subject is required",
  "access.users.form.create": "Create",
  "access.users.form.cancel": "Cancel",

  // The selected user.
  "access.users.register": "Register",
  "access.users.save": "Save",
  "access.users.approve": "Approve",
  "access.users.edit": "Edit",
  "access.users.delete": "Delete",
  "access.users.confirmDelete":
    'Delete user "{subject}"? This removes the identity record; their runs/memory are left intact. Existing tokens keep working until revoked.',
  "access.users.meta.subject": "subject",
  "access.users.meta.displayName": "display name",
  "access.users.meta.accessMode": "access mode",
  "access.users.meta.status": "status",
  "access.users.meta.erased": "erased",
  "access.users.meta.activity": "activity",
  "access.users.meta.lastRun": "last run",
  "access.users.unregistered": "unregistered",
  "access.users.status.erased": "erased",
  "access.users.status.active": "active",
  "access.users.status.disabled": "disabled",
  "access.users.status.pending": "pending",
  "access.users.groupsAccess": "groups · access",
  "access.users.accessUnavailable": "groups and bindings unavailable: {error}",
  "access.users.unregisteredHelp":
    "This subject ran agents without a user record. Register it to set its access mode and mint tokens for it.",

  // Guests of another tenant (pages/users/guests.tsx).
  "access.users.guest.mark": "guest",
  "access.users.guest.markLapsed": "guest, lapsed",
  "access.users.guest.new": "+ Guest",
  "access.users.guest.newTitle": "Admit a user of another tenant as a guest",
  "access.users.guest.newCrumb": "new guest",
  "access.users.guest.about": "A guest is a user of another tenant who works in this one under their own sign-in. Only tenants the deployment names as guest sources are accepted.",
  "access.users.guest.homeTenant": "home tenant",
  "access.users.guest.homeSubject": "home subject",
  "access.users.guest.homeRequired": "home tenant and home subject are required",
  "access.users.guest.badExpiry": "the expiry is not a valid time",
  "access.users.guest.groups": "groups",
  "access.users.guest.expires": "access ends (optional)",
  "access.users.guest.note": "note (optional)",
  "access.users.guest.noteLabel": "note",
  "access.users.guest.until": "guest until",
  "access.users.guest.noEnd": "no end set",
  "access.users.guest.admittedBy": "admitted by",
  "access.users.guest.admit": "Admit",
  "access.users.guest.edit": "Edit membership",
  "access.users.guest.remove": "Remove guest",
  "access.users.guest.confirmRemove": "End the membership of \"{subject}\"? Its tokens and app sign-ins stop at once and its running agents are cancelled. The user record stays, disabled.",
  "access.users.guest.lapsedHelp": "This membership has lapsed: it expired, the home user is gone, or its tenant is no longer a guest source. The guest cannot sign in. Remove it to end it for good.",

  // A user's tokens (pages/users/tokens.tsx).
  "access.users.tokens.label": "tokens",
  "access.users.tokens.mint": "Mint token",
  "access.users.tokens.minting": "minting…",
  "access.users.tokens.disabled":
    "this user is disabled — re-enable it to mint new tokens.",
  "access.users.tokens.newFor": "New token for “{name}”",
  "access.users.tokens.copy": "copy",
  "access.users.tokens.copied": "copied ✓",
  "access.users.tokens.dismiss": "dismiss",
  "access.users.tokens.scopes": "scopes",
  "access.users.tokens.col.scopes": "scopes",
  "access.users.tokens.col.created": "created",
  "access.users.tokens.col.status": "status",
  "access.users.tokens.expires": "expires {when}",
  "access.users.tokens.revoke": "revoke",
  "access.users.tokens.confirmRevoke":
    "Revoke this token? It stops authenticating immediately and cannot be undone.",
  "access.users.tokens.none": "no tokens minted for this user yet.",
  "access.users.tokens.status.active": "active",
  "access.users.tokens.status.expired": "expired",
  "access.users.tokens.status.revoked": "revoked",
} as const satisfies Catalog;
