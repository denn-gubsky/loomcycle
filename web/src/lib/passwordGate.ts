// The password gate's browser side (RFC FA P2). loomcycle's own pages are the
// only place a password is typed: the login form, an invite's page, a reset's
// page and the account page. Every call is a same-origin JSON POST; the invite
// and reset codes travel in the body, never in a URL.

import { UI_REQUEST_HEADER } from "./uiSession";
import { type AccessT, englishAccessT } from "../i18n/access";
import { accessSignin } from "../i18n/en/access/signin";

/** A refusal from the server: its code, message and any extra fields. */
export interface Refusal {
  code: string;
  error?: string;
  min_length?: number;
  /** The Retry-After header, in seconds. */
  retry_after?: number;
  /** For "second_factor_required" (RFC FA P6): the passkey offer to answer,
   *  and whether an authenticator code would do instead. */
  webauthn?: { ceremony: string; publicKey: Record<string, unknown> };
  otp?: boolean;
}

export type Result<T> = { ok: true; data: T } | { ok: false; refusal: Refusal };

/** A passkey's answer to an offer, as a request carries it (passkeys.ts). */
export type PasskeyAnswerJSON = { ceremony: string; credential: unknown };

export async function call<T>(fetchImpl: typeof fetch, method: string, path: string, body?: unknown): Promise<Result<T>> {
  let r: Response;
  try {
    r = await fetchImpl(path, {
      method,
      credentials: "same-origin",
      headers: { "Content-Type": "application/json", [UI_REQUEST_HEADER]: "1" },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
  } catch {
    return { ok: false, refusal: { code: "network" } };
  }
  if (r.status === 204) return { ok: true, data: {} as T };
  let parsed: unknown = null;
  try {
    parsed = await r.json();
  } catch {
    parsed = null;
  }
  if (r.ok) return { ok: true, data: (parsed ?? {}) as T };
  const p = (parsed ?? {}) as Partial<Refusal>;
  return {
    ok: false,
    refusal: {
      code: typeof p.code === "string" ? p.code : "refused",
      error: p.error,
      min_length: p.min_length,
      retry_after: Number(r.headers.get("Retry-After")) || undefined,
      webauthn: p.webauthn,
      otp: p.otp,
    },
  };
}

/** The code a link carries in its fragment ("#lci_…"). The fragment never
 *  reaches the server's logs; the page sends it in a POST body. */
export function codeFromHash(hash: string): string {
  const raw = hash.startsWith("#") ? hash.slice(1) : hash;
  return /^lc[ir]_[A-Za-z0-9_-]{20,60}$/.test(raw) ? raw : "";
}

/** Removes the code from the address bar and history once read. */
export function forgetHash(win: Window = window): void {
  try {
    win.history.replaceState(null, "", win.location.pathname + win.location.search);
  } catch {
    /* best effort */
  }
}

export interface TotpEnrolment {
  secret: string;
  otpauth_uri: string;
  enrolment: string;
}

export interface InviteInfo {
  gate: string;
  login: string;
  email: string;
  /** For an invite to an existing account that already has a second factor:
   *  which, to confirm (no new authenticator is offered then). */
  has_totp?: boolean;
  has_passkey?: boolean;
  require_mfa: boolean;
  min_length: number;
  min_length_with_mfa: number;
  expires_at: string;
  totp?: TotpEnrolment;
  /** The app the link names (?app=), when it serves the invite's tenant:
   *  read with parseAppBranding. */
  app?: unknown;
}

export interface ResetInfo {
  gate: string;
  login: string;
  has_totp: boolean;
  /** The account has a passkey: the reset is confirmed with it. */
  has_passkey?: boolean;
  require_mfa: boolean;
  min_length: number;
  min_length_with_mfa: number;
  expires_at: string;
  totp?: TotpEnrolment;
  /** As InviteInfo's. */
  app?: unknown;
}

export interface Redeemed {
  redirect: string;
  login: string;
  recovery_codes: string[] | null;
  /** A reset's answer: the passkeys it kept (added before the password was
   *  last set), named for the person to check. */
  passkeys?: ResetPasskey[];
  /** The passkeys the reset removed: those added since the password was
   *  last set. */
  removed_passkeys?: ResetPasskey[];
}

export interface ResetPasskey {
  name: string;
  created_at: string;
  last_used_at?: string;
  /** The passkey that confirmed this reset, kept for that reason. */
  used_for_reset?: boolean;
}

export interface AccountInfo {
  gate: string;
  login: string;
  has_totp: boolean;
  recovery_codes_left: number;
  require_mfa: boolean;
}

export const signInWithPassword = (
  gate: string,
  login: string,
  password: string,
  otp: string,
  f: typeof fetch = fetch,
  webauthn?: PasskeyAnswerJSON,
) => call<object>(f, "POST", "/v1/_auth/complete/" + encodeURIComponent(gate), { login, password, otp, webauthn });

// The link's app is sent only when it names one, so the request is what it
// always was otherwise.
export const inviteInfo = (code: string, app = "", f: typeof fetch = fetch) =>
  call<InviteInfo>(f, "POST", "/v1/_auth/invite/info", app ? { code, app } : { code });

export const redeemInvite = (
  req: {
    code: string;
    login: string;
    password: string;
    totp_enrolment?: string;
    totp_code?: string;
    otp?: string;
    webauthn?: PasskeyAnswerJSON;
  },
  f: typeof fetch = fetch,
) => call<Redeemed>(f, "POST", "/v1/_auth/invite", req);

export const resetInfo = (code: string, app = "", f: typeof fetch = fetch) =>
  call<ResetInfo>(f, "POST", "/v1/_auth/reset/info", app ? { code, app } : { code });

export const completeReset = (
  req: { code: string; password: string; otp?: string; webauthn?: PasskeyAnswerJSON; totp_enrolment?: string; totp_code?: string },
  f: typeof fetch = fetch,
) => call<Redeemed>(f, "POST", "/v1/_auth/reset", req);

export const accountInfo = (f: typeof fetch = fetch) => call<AccountInfo>(f, "GET", "/v1/_auth/account");

export const changePassword = (
  current_password: string,
  new_password: string,
  otp: string,
  f: typeof fetch = fetch,
  webauthn?: PasskeyAnswerJSON,
) => call<object>(f, "POST", "/v1/_auth/password", { current_password, new_password, otp, webauthn });

export const totpBegin = (f: typeof fetch = fetch) => call<TotpEnrolment>(f, "POST", "/v1/_auth/totp/begin", {});

export const totpConfirm = (
  req: { current_password: string; otp: string; enrolment: string; code: string; webauthn?: PasskeyAnswerJSON },
  f: typeof fetch = fetch,
) => call<{ recovery_codes: string[] }>(f, "POST", "/v1/_auth/totp/confirm", req);

export const totpRemove = (current_password: string, otp: string, f: typeof fetch = fetch, webauthn?: PasskeyAnswerJSON) =>
  call<object>(f, "DELETE", "/v1/_auth/totp", { current_password, otp, webauthn });

/** The text a refusal shows the person, in the page's language when the
 *  caller passes its translator (English otherwise). The English lives in the
 *  access catalog under access.signin.refusal.<code>. */
export function refusalText(r: Refusal, t: AccessT = englishAccessT): string {
  if (r.code === "password_too_short" && r.min_length) {
    return t("access.signin.refusal.password_too_short_min", { min: r.min_length });
  }
  // The server is only busy: nobody is held back for minutes.
  if (r.code === "too_many_attempts" && r.retry_after && r.retry_after <= 10) {
    return t("access.signin.refusal.too_many_attempts_busy");
  }
  const key = `access.signin.refusal.${r.code}`;
  return Object.hasOwn(accessSignin, key) ? t(key as keyof typeof accessSignin) : t("access.signin.refusal.other");
}

/** The minimum password length the policy applies (NIST SP 800-63B-4): 15 as
 *  the only factor, 8 with an authenticator. */
export function minLength(info: { min_length: number; min_length_with_mfa: number }, withMFA: boolean): number {
  return withMFA ? info.min_length_with_mfa : info.min_length;
}
