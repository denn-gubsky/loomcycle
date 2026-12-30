// OIDC gate plumbing for the Web UI (RFC FA P1). A sign-in through an identity
// provider is a top-level navigation: the server sets a short login cookie,
// sends the browser to the provider, and the provider sends it back to the
// server, which answers with a session cookie and a redirect into the UI. The
// page never sees a provider token; all it does is link to the start route
// and, after a failure, show the opaque reason the server put in ?error=.

import { type AccessT, englishAccessT } from "../i18n/access";
import { accessSignin } from "../i18n/en/access/signin";

/** The kinds that sign in by redirecting to a provider: an OIDC or OAuth
 *  provider, or an external gate (RFC FA §3.5) that sends the browser back
 *  signed in. */
export const REDIRECT_GATE_KINDS = ["oidc", "oauth", "external"];

/** The start URL of a redirect login. returnTo must be a /ui path (the server
 *  refuses anything else); reauth asks the provider to authenticate again;
 *  anotherAccount asks it which account to use instead of answering with the
 *  one the browser holds. */
export function redirectLoginHref(gate: string, returnTo = "", reauth = false, anotherAccount = false): string {
  const q = new URLSearchParams();
  if (returnTo.startsWith("/ui")) q.set("return_to", returnTo);
  if (reauth) q.set("reauth", "1");
  if (anotherAccount) q.set("another_account", "1");
  const qs = q.toString();
  return "/v1/_auth/login/" + encodeURIComponent(gate) + (qs ? "?" + qs : "");
}

/** The login page for a person who signs in again as somebody else. */
export const ANOTHER_ACCOUNT_LOGIN = "/ui/login?another_account=1";

/** The ?error= codes that mean this account was refused, so trying again with
 *  the same one cannot help. */
const REFUSED_ACCOUNT = ["login_failed", "access_denied", "account_unlinked"];

/** Whether a sign-in started from the login page with this query must let the
 *  person choose another account. */
export function asksAnotherAccount(search: string): boolean {
  const q = new URLSearchParams(search);
  return q.get("another_account") === "1" || REFUSED_ACCOUNT.includes(q.get("error") ?? "");
}

/** The message for a ?error= code a redirect login came back with. */
export function redirectLoginError(code: string, t: AccessT = englishAccessT): string {
  if (!code) return "";
  const key = `access.signin.redirect.error.${code}`;
  return Object.hasOwn(accessSignin, key) ? t(key as keyof typeof accessSignin) : t("access.signin.failed");
}
