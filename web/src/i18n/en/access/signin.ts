import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the public sign-in pages (RFC HQ P8e): LoginView, InviteView,
// ResetView, PendingView, DeviceView, LogoutView and PasswordGateParts, and the
// refusal texts of the libs behind them (passwordGate, oidcGate, headerGate,
// deviceLogin). The pages render outside the Layout but inside the app's
// I18nRoot, so the chosen language applies before sign-in too.
//
// A refusal key ends in the server's refusal code as it is on the wire.
export const accessSignin = {
  // The login page.
  "access.signin.login.title": "Sign in",
  "access.signin.login.toApp": "to {app}",
  "access.signin.login.toAppAt": "to {app} at {destination}",
  // On every page shown for an app: whose page it is.
  "access.signin.login.through": "Signing in to {app} through loomcycle",
  "access.signin.loading": "Loading…",
  "access.signin.login.noGates": "This server offers no way to sign in to the Web UI.",
  "access.signin.login.unknownGates": "This page cannot offer this server's sign-in methods: {gates}.",
  // An app that accepts only some gates, and the browser's session is from another.
  "access.signin.login.appNeedsOtherGate": "{app} needs a different sign-in. Sign in with one of the options below.",
  "access.signin.login.appNeedsNewSignIn": "{app} asks you to sign in again, or with another account.",
  "access.signin.signIn": "Sign in",
  "access.signin.continue": "Continue",

  // The token gate.
  "access.signin.token.intro":
    "Paste your access token. A {scope} token signs you in as super-admin (all tenants); any other token opens just its own tenant’s workspace.",
  "access.signin.token.placeholder": "lct_…  (or the legacy LOOMCYCLE_AUTH_TOKEN)",
  "access.signin.token.hint": "Tokens are minted with {command}. Lost tokens are rotated, not recovered.",
  "access.signin.token.refusal.invalid_credentials": "That token was not accepted — check it and try again.",
  "access.signin.token.refusal.insecure_transport":
    "This server only signs you in over HTTPS. Open it through its https:// address, or ask the operator to enable sign-in over plain HTTP for this network.",
  "access.signin.token.refusal.throttled": "Too many wrong tokens from this address. Wait 15 minutes, then try again.",
  "access.signin.token.refusal.gate_unavailable": "This server does not accept a pasted token.",
  "access.signin.token.refusal.cross_site_login_refused": "Sign-in must start from this page.",
  "access.signin.failed": "Sign-in failed — try again.",

  // The header (proxy) gate.
  "access.signin.header.signedInBy": "Signed in by {label}.",
  "access.signin.header.continue": "Continue as signed in by {label}",
  "access.signin.header.refusal.no_assertion":
    "This page did not reach loomcycle through {label}. Open loomcycle at the address {label} protects.",
  "access.signin.header.refusal.invalid_credentials":
    "{label} did not vouch for you, or your account here is not enabled. Ask your administrator.",
  "access.signin.header.refusal.insecure_transport": "This server only signs you in over HTTPS.",
  "access.signin.header.refusal.cross_site_login_refused": "Sign-in must start from this page.",
  "access.signin.header.refusal.network": "The server could not be reached — try again.",

  // A redirect (OIDC) gate's ?error= on return.
  "access.signin.redirect.error.login_failed": "Sign-in was refused. If you should have access, ask your administrator. You can try again with another account.",
  "access.signin.redirect.error.account_unlinked": "This account was unlinked, so it cannot sign in. If you unlinked it yourself, sign in another way and link it again; otherwise ask your administrator.",
  "access.signin.redirect.error.login_expired": "The sign-in took too long or was already used. Try again.",
  "access.signin.redirect.error.access_denied": "The identity provider did not let you sign in. You can try again with another account.",
  "access.signin.redirect.error.insecure_transport":
    "This server only signs you in over HTTPS. Open it through its https:// address, or ask the operator to enable sign-in over plain HTTP for this network.",
  "access.signin.redirect.error.too_many_attempts":
    "Too many sign-in attempts from this network. Wait a few minutes and try again.",
  "access.signin.redirect.error.gate_unavailable": "That sign-in method is unavailable right now. Try again later.",
  "access.signin.redirect.error.return_to_refused": "That sign-in link is not valid.",

  // The password gate.
  "access.signin.password.confirmPasskey": "Confirm with your passkey",
  "access.signin.password.forgot": "Forgot your password? Ask your administrator for a reset link.",
  "access.signin.password.login": "Login",
  "access.signin.password.password": "Password",
  "access.signin.password.signingInAs": "Signing in as {login}.",
  "access.signin.password.anotherAccount": "Use another account",
  "access.signin.password.otpLabel": "One-time code",
  "access.signin.password.otpHint": "The code from your authenticator app, or one of your recovery codes.",

  // The passkey gate.
  "access.signin.passkey.unsupported": "{label}: this browser cannot use passkeys.",
  "access.signin.passkey.signIn": "Sign in with a passkey",
  "access.signin.passkey.notAccepted": "That passkey was not accepted.",

  // The password gate's refusals (lib/passwordGate.ts), shared by the login,
  // invite, reset and account pages.
  "access.signin.refusal.invalid_credentials": "That login and password were not accepted.",
  "access.signin.refusal.otp_required": "Enter the 6-digit code from your authenticator app, or a recovery code.",
  "access.signin.refusal.invalid_otp": "That code was not accepted.",
  "access.signin.refusal.too_many_attempts": "Too many attempts. Wait a few minutes and try again.",
  "access.signin.refusal.too_many_attempts_busy": "Many people are signing in right now. Try again in a moment.",
  "access.signin.refusal.mfa_enrolment_required":
    "This sign-in needs an authenticator app and your account has none. Ask your administrator for a reset link.",
  "access.signin.refusal.link_invalid":
    "This link is not valid. It may have been used or have expired; ask for a new one.",
  "access.signin.refusal.login_taken": "That login is taken. Choose another.",
  "access.signin.refusal.login_fixed": "This invitation is for a specific login.",
  "access.signin.refusal.invalid_login": "A login must be 2 to 254 characters, with no spaces.",
  "access.signin.refusal.password_too_short": "That password is too short.",
  "access.signin.refusal.password_too_short_min": "That password is too short: use at least {min} characters.",
  "access.signin.refusal.password_too_long": "That password is too long.",
  "access.signin.refusal.password_breached":
    "That password appears in a list of breached or common passwords. Choose another.",
  "access.signin.refusal.password_is_login": "Your password must not be your login or e-mail.",
  "access.signin.refusal.totp_required": "This sign-in needs an authenticator app. Add it below.",
  "access.signin.refusal.invalid_totp":
    "The authenticator code was not accepted. Check the app's clock and try the next code.",
  "access.signin.refusal.reauth_failed": "Your current password or code was not accepted.",
  "access.signin.refusal.insecure_transport":
    "This server only signs you in over HTTPS. Open it through its https:// address.",
  "access.signin.refusal.session_required": "Sign in with your login and password to manage this account.",
  "access.signin.refusal.home_tenant_required": "Go back to your own tenant to do this.",
  "access.signin.refusal.mfa_required": "This sign-in requires an authenticator app; it cannot be removed.",
  "access.signin.refusal.network": "The server could not be reached.",
  "access.signin.refusal.second_factor_required": "Confirm with your passkey.",
  "access.signin.refusal.second_factor_exists": "This account already has a second factor. Confirm with it instead.",
  "access.signin.refusal.second_factor_unavailable":
    "Your account signs in with a passkey, which this server cannot use right now, and has no authenticator app. Ask your administrator.",
  "access.signin.refusal.passkey_cancelled": "The passkey was not used. Try again.",
  "access.signin.refusal.passkey_not_accepted": "The passkey was not accepted. Try again.",
  "access.signin.refusal.passkey_exists": "That passkey is already registered.",
  "access.signin.refusal.credentials_changed":
    "Your password changed while the passkey was being added. Sign in again and add it again.",
  "access.signin.refusal.passkeys_unavailable": "Passkeys are not available on this server.",
  "access.signin.refusal.passkey_needs_user_session":
    "Sign in with your password, a passkey or your identity provider to manage passkeys.",
  "access.signin.refusal.password_required": "Enter your current password above to confirm it is you.",
  "access.signin.refusal.too_many_passkeys": "This account has as many passkeys as it can keep. Remove one first.",
  "access.signin.refusal.last_sign_in_method":
    "This passkey is the only way to sign in to this account. Add another first.",
  "access.signin.refusal.last_second_factor":
    "This sign-in needs a second factor. Add an authenticator app or another passkey first.",
  "access.signin.refusal.reauth_required": "Sign in again to make this change.",
  "access.signin.refusal.password_too_weak_alone":
    "Without a second factor your password must stand alone: set a longer one.",
  "access.signin.refusal.other": "That did not work. Try again.",

  // The invitation page.
  "access.signin.invite.title": "Create your account",
  "access.signin.invite.signedIn": "You are signed in",
  "access.signin.invite.loginPlaceholder": "Login (your e-mail, or a name)",
  "access.signin.confirmWithPasskey": "You will confirm with your passkey.",
  "access.signin.codeLabel": "Authenticator code",
  "access.signin.codePlaceholder": "Code from your authenticator app",
  "access.signin.invite.addTotp": "Also add an authenticator app (a shorter password is then allowed)",
  "access.signin.invite.submit": "Create account and sign in",

  // The password reset page.
  "access.signin.reset.title": "Set a new password",
  "access.signin.reset.for": "For {login}",
  "access.signin.reset.addTotp": "Also add an authenticator app",
  "access.signin.reset.submit": "Set password and sign in",

  // The pieces the password pages share (PasswordGateParts).
  "access.signin.totp.legend": "Authenticator app",
  "access.signin.totp.intro":
    "Add this account to your authenticator app (any TOTP app): open {link} on your phone, or enter the key below by hand. Then type the 6-digit code it shows.",
  "access.signin.totp.link": "this link",
  "access.signin.totp.key": "Authenticator key",
  "access.signin.totp.code": "Authenticator code",
  "access.signin.recovery.title": "Save your recovery codes",
  "access.signin.recovery.intro":
    "Each code signs you in once if you lose your authenticator. They are shown only now: store them somewhere safe.",
  "access.signin.recovery.saved": "I have saved these codes",
  "access.signin.resetPasskeys.unnamed": "Unnamed passkey",
  "access.signin.resetPasskeys.added": "added {date}",
  "access.signin.resetPasskeys.usedForReset": " (used for this reset)",
  "access.signin.resetPasskeys.title": "Check your passkeys",
  "access.signin.resetPasskeys.done": "Your password is reset and every other sign-in has ended.",
  "access.signin.resetPasskeys.removed":
    "These passkeys were added since your password was last set, so the reset removed them. Register yours again from your account page.",
  "access.signin.resetPasskeys.kept":
    "These passkeys were kept: they are older than your previous password, or you used one to confirm this reset. They can still sign in to your account. If one is not yours, remove it on your account page now.",
  "access.signin.newPassword.label": "New password",
  "access.signin.newPassword.placeholder": "New password (at least {min} characters)",
  "access.signin.newPassword.repeat": "Repeat the new password",
  "access.signin.newPassword.hint":
    "Long is strong: a few unrelated words make a good password. Pasting from a password manager is fine.",

  // The pending-approval page.
  "access.signin.pending.approved": "You are approved",
  "access.signin.pending.title": "Awaiting approval",
  "access.signin.pending.bodyAs":
    "You are signed in as {subject}, but an operator has not approved your account yet. You can reach nothing until they do; reload this page after they tell you.",
  "access.signin.pending.body":
    "You are signed in, but an operator has not approved your account yet. You can reach nothing until they do; reload this page after they tell you.",
  "access.signin.signOut": "Sign out",

  // The sign-out page.
  "access.signin.logout.title": "Sign out?",
  "access.signin.logout.body": "This ends your session on the server.",
  "access.signin.logout.failed":
    "The session could not be ended on the server. Try again; until it succeeds, this browser stays signed in.",
  "access.signin.logout.stay": "Stay signed in",

  // The device approval page.
  "access.signin.device.title": "Sign in a device",
  "access.signin.device.checking": "Checking your session…",
  "access.signin.device.signInFirst": "Sign in first. You will come back here to approve the device.",
  "access.signin.device.approved": "Approved. You can return to your terminal; it signs in within a few seconds.",
  "access.signin.device.denied": "Denied. The device was not signed in.",
  "access.signin.device.asking": "{client} is asking to sign in as {subject}.",
  "access.signin.device.askingTenant": "{client} is asking to sign in as {subject} (tenant {tenant}).",
  "access.signin.device.requestedFrom": "Requested from",
  "access.signin.device.unknownAddress": "unknown address",
  "access.signin.device.started": "Started",
  "access.signin.device.access": "Access",
  "access.signin.device.ownAccess": "your own",
  "access.signin.device.approveHint": "Approve only if you started this login yourself, just now.",
  "access.signin.device.approve": "Approve",
  "access.signin.device.deny": "Deny",
  "access.signin.device.enterCode": "Enter the code your device shows.",
  "access.signin.device.code": "Device code",
  "access.signin.device.refusal.code_invalid":
    "That code is not valid or has expired. Check it, or start the login again on your device.",
  "access.signin.device.refusal.too_many_attempts": "Too many wrong codes. Wait a few minutes and try again.",
  "access.signin.device.refusal.device_not_allowed": "Your account cannot approve a device login here.",
  "access.signin.device.refusal.session_required": "Sign in first, then come back to this page.",
  "access.signin.device.refusal.home_tenant_required": "Go back to your own tenant to do this.",
  "access.signin.device.refusal.device_login_disabled": "Device login is not enabled on this server.",
  "access.signin.device.refusal.network": "The server could not be reached.",
} as const satisfies Catalog;
