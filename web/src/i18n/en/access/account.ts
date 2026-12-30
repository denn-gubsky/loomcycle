import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the account page (RFC HQ P8e): AccountView, PasskeySection,
// LinkedSignIns, and the link refusals of lib/identityLinks.ts. The page's
// lowercase labels (the tree header, the section labels, the facts grid) stay
// lowercase in the translations.
export const accessAccount = {
  // AccountView.
  "access.account.title": "Account",
  "access.account.part.password": "Password",
  "access.account.part.totp": "Authenticator app",
  "access.account.part.passkeys": "Passkeys",
  "access.account.part.methods": "Sign-in methods",
  "access.account.mark.off": "off",
  "access.account.mark.setUp": "set up",
  "access.account.mark.notSetUp": "not set up",
  "access.account.yourSignIn": "your sign-in",
  "access.account.loadingTree": "loading…",
  "access.account.listLabel": "account list",
  "access.account.loading": "Loading…",
  "access.account.confirmItIsYou": "confirm it is you",
  "access.account.currentPassword": "Current password",
  "access.account.codeLabel": "Authenticator code",
  "access.account.codePlaceholder": "Code from your authenticator app",
  "access.account.fact.signedInAs": "signed in as",
  "access.account.fact.signIn": "sign-in",
  "access.account.fact.aChange": "a change",
  "access.account.fact.signsOutOthers": "signs out your other browsers",
  "access.account.newPassword": "new password",
  "access.account.passwordChanged": "Password changed. Your other browsers are signed out.",
  "access.account.changePassword": "Change password",
  "access.account.fact.status": "status",
  "access.account.totp.setUp": "set up",
  "access.account.totp.notSetUp": "not set up: an authenticator protects the account if the password leaks",
  "access.account.fact.recoveryCodes": "recovery codes",
  "access.account.totp.codesLeft": { one: "{count} left", other: "{count} left" },
  "access.account.fact.required": "required",
  "access.account.totp.requiredYes": "yes, by this sign-in: it can be replaced, not removed",
  "access.account.totp.addToApp": "add it to your app",
  "access.account.totp.changeIt": "change it",
  "access.account.totp.replace": "Replace authenticator",
  "access.account.totp.setUpButton": "Set up authenticator",
  "access.account.totp.confirm": "Confirm authenticator",
  "access.account.cancel": "Cancel",
  "access.account.totp.removed": "Authenticator removed.",
  "access.account.totp.remove": "Remove authenticator",
  "access.account.subtitle.signedInAs": "signed in as {login} through {gate}",
  "access.account.subtitle.noPassword":
    "signed in through an identity provider or a passkey: there is no password to manage",

  // PasskeySection.
  "access.account.passkeys.added": "Passkey added.",
  "access.account.passkeys.removed": "Passkey removed.",
  "access.account.passkeys.unavailable": "Passkeys are not available on this server.",
  "access.account.passkeys.yours": "your passkeys",
  "access.account.passkeys.none":
    "None yet. A passkey is a second factor for your password, and signs you in without one where the server offers a passkey sign-in.",
  "access.account.passkeys.flagged":
    "Refused: its signature counter went backwards (a possible copy). Remove it.",
  "access.account.passkeys.addedOn": "added {date}",
  "access.account.passkeys.addedOnUsed": "added {date}, last used {used}",
  "access.account.passkeys.remove": "Remove",
  "access.account.passkeys.addOne": "add one",
  "access.account.passkeys.name": "Passkey name",
  "access.account.passkeys.namePlaceholder": "Name it (e.g. laptop, security key)",
  "access.account.passkeys.add": "Add a passkey",

  // LinkedSignIns.
  "access.account.links.confirmUnlink": "Unlink {label}? Everything signed in with it is signed out. The account can sign in again only after you link it while signed in another way, or an administrator links it. If you have no other way to sign in, you will need an administrator.",
  "access.account.links.linked": "Linked {label}.",
  "access.account.links.signInAgainWith": "Sign in again with {label}",
  "access.account.links.signOutAndIn": "Sign out and sign in again, then link the account within a few minutes.",
  "access.account.links.youCanSignInWith": "you can sign in with",
  "access.account.links.none": "No linked sign-in yet.",
  "access.account.links.unlink": "Unlink",
  "access.account.links.operatorOnly": "managed by your organisation; only an administrator can unlink it",
  "access.account.links.linkAnother": "link another",
  "access.account.links.link": "Link {label}",
  "access.account.links.error.reauth_required": "Sign in again first — linking an account needs a recent sign-in.",
  "access.account.links.error.already_linked": "An account of that sign-in method is linked already; unlink it first.",
  "access.account.links.error.same_gate": "You are signed in through that method already.",
  "access.account.links.error.link_needs_own_session": "Link accounts from your own signed-in browser session.",
  "access.account.links.error.link_failed":
    "The account could not be linked. It may belong to someone else, or the sign-in was not fresh.",
  "access.account.links.error.account_unlinked":
    "This account was unlinked, and you cannot link it again yourself. Ask your administrator.",
  "access.account.links.error.too_many_attempts": "Too many sign-in attempts. Wait a few minutes and try again.",
  "access.account.links.error.other": "The account could not be linked — try again.",
} as const satisfies Catalog;
