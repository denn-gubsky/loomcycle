// The header gate's browser side (RFC FA P3). A proxy in front of loomcycle
// (Cloudflare Access, an AWS ALB, a forward-auth proxy) already signed the
// person in and adds a signed assertion to every request it forwards, so
// there is nothing to type: the login page offers one button, and its
// same-origin POST carries the proxy's assertion to the server, which turns
// it into a session. Never sent on page load — a page that signs in when it
// opens can be made to by any link.

import { UI_REQUEST_HEADER } from "./uiSession";
import { type AccessT, englishAccessT } from "../i18n/access";
import { accessSignin } from "../i18n/en/access/signin";

/** Signs in through a header gate. "" on success, else the refusal code. */
export async function signInThroughProxy(gate: string, fetchImpl: typeof fetch = fetch): Promise<string> {
  let r: Response;
  try {
    r = await fetchImpl("/v1/_auth/complete/" + encodeURIComponent(gate), {
      method: "POST",
      credentials: "same-origin",
      headers: { [UI_REQUEST_HEADER]: "1" },
    });
  } catch {
    return "network";
  }
  if (r.status === 204) return "";
  try {
    const body = (await r.json()) as { code?: string };
    return body.code || "refused";
  } catch {
    return "refused";
  }
}

/** What to tell the person for a refusal, in the page's language when the
 *  caller passes its translator. */
export function proxyRefusalText(code: string, label: string, t: AccessT = englishAccessT): string {
  const key = `access.signin.header.refusal.${code}`;
  return Object.hasOwn(accessSignin, key) ? t(key as keyof typeof accessSignin, { label }) : t("access.signin.failed");
}
