import { useEffect, useState } from "react";
import { type LoginConfig, type LoginGate, parseLoginConfig } from "../lib/uiSession";
import { refusalText as passwordRefusalText, signInWithPassword } from "../lib/passwordGate";
import { REDIRECT_GATE_KINDS, asksAnotherAccount, redirectLoginError, redirectLoginHref } from "../lib/oidcGate";
import { afterSignInHref, appAcceptsGate, appReturnTo, appSignInRequest, mayAutoContinue } from "../lib/appSignIn";
import { signedInDestination } from "../lib/returnPath";
import { proxyRefusalText, signInThroughProxy } from "../lib/headerGate";
import {
  type PasskeyOffer,
  assertPasskey,
  passkeyLoginBegin,
  passkeyLoginComplete,
  passkeysSupported,
} from "../lib/passkeys";
import { type AccessT, useAccessT } from "../i18n/access";
import { accessSignin } from "../i18n/en/access/signin";
import { brandedCard, brandedPage } from "../lib/appBranding";
import { useAppTheme } from "../lib/appTheme";
import { AppBrand, AppThrough } from "../components/AppBrand";

// LoginView is the sign-in page. It renders from /ui/login-config.json: the
// deployment's mode and its gates (name, kind, label) — nothing else about the
// server is known before sign-in. Each gate kind has its own form: `token`, the
// paste box (BaseAuthGate), and `password`, a login and password with a
// second factor (an authenticator code or a passkey) when the account has one
// (NaiveAuthGate), `oidc`, a button that starts a sign-in at the identity
// provider (a top-level navigation; the provider sends the browser back to
// the server), `header`, one button for a proxy that already signed the
// person in (HeaderGate), and `passkey`, a password-less sign-in with a
// passkey. A gate kind this page does not know is listed but not offered.
//
// Signing in creates a server-side session: the browser gets an HttpOnly
// session cookie and never keeps the token. The token travels once, in an
// Authorization header to POST /ui/session — never in a URL, history, Referer
// or an access log.
//
// App sign-in: an app (loomboard) that sends a person to the server's
// authorize step arrives here as ?oauth=<request> when the browser has no
// session. The page names the app, and once the person is signed in — or at
// once, when the browser already is — it goes back to the authorize step,
// which hands the app its code (lib/appSignIn.ts).
//
// The postMessage handoff: a configured first-party origin
// (auth.login_origins in the yaml — e.g. the loomcycle.cloud landing that mints
// tenant tokens) may hand a bearer over an origin-pinned message; the receiver
// exchanges it for a session the same way. The server lists origins only in
// token mode, so in strict mode the receiver stays off.

// signInWithToken exchanges a bearer for a session. Returns "" on success, or
// the server's refusal code.
async function signInWithToken(token: string): Promise<string> {
  const r = await fetch("/ui/session", {
    method: "POST",
    credentials: "same-origin",
    headers: { Authorization: "Bearer " + token },
  });
  if (r.status === 204) return "";
  try {
    const body = (await r.json()) as { code?: string };
    return body.code || "refused";
  } catch {
    return "refused";
  }
}

function refusalMessage(code: string, t: AccessT): string {
  const key = `access.signin.token.refusal.${code}`;
  return Object.hasOwn(accessSignin, key) ? t(key as keyof typeof accessSignin) : t("access.signin.failed");
}

function TokenGateForm({ gate, disabled, next }: { gate: LoginGate; disabled: boolean; next: string }) {
  const tr = useAccessT();
  const [token, setToken] = useState("");
  const [error, setError] = useState("");
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    const t = token.trim();
    if (!t) return;
    setError("");
    const refused = await signInWithToken(t);
    if (refused === "") {
      window.location.href = next;
    } else {
      setError(refusalMessage(refused, tr));
    }
  };
  return (
    <form onSubmit={submit}>
      <p className="login-sub">
        {tr.rich("access.signin.token.intro", { scope: <code>{/* i18n-allow: scope name */}substrate:admin</code> })}
      </p>
      <input
        className="login-input"
        type="password"
        aria-label={gate.label}
        value={token}
        onChange={(e) => setToken(e.target.value)}
        placeholder={tr("access.signin.token.placeholder")}
        autoFocus
        spellCheck={false}
        autoComplete="off"
        disabled={disabled}
      />
      {error && (
        <p className="login-error" role="alert">
          {error}
        </p>
      )}
      <button className="login-btn" type="submit" disabled={disabled || token.trim() === ""}>
        {tr("access.signin.signIn")}
      </button>
      <p className="login-hint">
        {tr.rich("access.signin.token.hint", { command: <code>{/* i18n-allow: CLI command */}loomcycle operator-token create</code> })}
      </p>
    </form>
  );
}

// HeaderGateForm signs in through a proxy that already authenticated the
// person (Cloudflare Access, an AWS ALB, a forward-auth proxy): the button's
// request carries the proxy's signed assertion. It never signs in on its own
// when the page opens.
function HeaderGateForm({ gate, disabled, next }: { gate: LoginGate; disabled: boolean; next: string }) {
  const t = useAccessT();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError("");
    setBusy(true);
    const refused = await signInThroughProxy(gate.name);
    setBusy(false);
    if (refused === "") {
      window.location.href = next;
    } else {
      setError(proxyRefusalText(refused, gate.label, t));
    }
  };
  return (
    <form onSubmit={submit} aria-label={gate.label}>
      <p className="login-sub">{t("access.signin.header.signedInBy", { label: gate.label })}</p>
      {error && (
        <p className="login-error" role="alert">
          {error}
        </p>
      )}
      <button className="login-btn" type="submit" disabled={disabled || busy}>
        {t("access.signin.header.continue", { label: gate.label })}
      </button>
    </form>
  );
}

// PasswordGateForm signs in with a login and a password. The login names the
// account on its own (it is unique per gate), so no tenant is asked. When the
// account has a second factor the server asks for it after the password is
// accepted: the form shows the code field, and — for an account with a
// passkey — a button that confirms with the passkey (each offer is single
// use; signing in again fetches a new one).
function PasswordGateForm({ gate, disabled, next }: { gate: LoginGate; disabled: boolean; next: string }) {
  const t = useAccessT();
  const [login, setLogin] = useState("");
  const [pw, setPw] = useState("");
  const [otp, setOtp] = useState("");
  const [needOtp, setNeedOtp] = useState(false);
  const [offer, setOffer] = useState<PasskeyOffer | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const send = async (webauthn?: { ceremony: string; credential: unknown }) => {
    setBusy(true);
    setError("");
    const r = await signInWithPassword(gate.name, login, pw, webauthn ? "" : otp, fetch, webauthn);
    setBusy(false);
    if (r.ok) {
      window.location.href = next;
      return;
    }
    if (r.refusal.code === "second_factor_required" && r.refusal.webauthn) {
      setOffer(r.refusal.webauthn);
      setNeedOtp(r.refusal.otp === true);
      return;
    }
    setOffer(null);
    if (r.refusal.code === "otp_required") {
      setNeedOtp(true);
      if (otp === "") return;
    }
    setError(passwordRefusalText(r.refusal, t));
  };
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (login.trim() === "" || pw === "") return;
    await send();
  };
  const usePasskey = async () => {
    if (!offer) return;
    let answer = null;
    try {
      answer = await assertPasskey(offer);
    } catch {
      answer = null;
    }
    setOffer(null);
    if (!answer) {
      setError(passwordRefusalText({ code: "passkey_cancelled" }, t));
      return;
    }
    await send(answer);
  };
  // The code is its own step: once the server asks for one, the login and
  // password fields leave the page and the code field is the only one left.
  // Shown together, a password manager rescanning the form read the new,
  // focused text field as the username field of a two-step sign-in and
  // filled the login into it. The password stays in state and goes again
  // with the code.
  const restart = () => {
    setNeedOtp(false);
    setOtp("");
    setPw("");
    setOffer(null);
    setError("");
  };
  const fieldsOff = disabled || busy;
  return (
    <form onSubmit={submit} aria-label={gate.label}>
      <h2 className="login-gate">{gate.label}</h2>
      {needOtp ? (
        <OtpStepFields login={login} otp={otp} onOtp={setOtp} onRestart={restart} disabled={fieldsOff} />
      ) : (
        <PasswordStepFields login={login} pw={pw} onLogin={setLogin} onPw={setPw} disabled={fieldsOff} />
      )}
      {error && (
        <p className="login-error" role="alert">
          {error}
        </p>
      )}
      {offer && passkeysSupported() && (
        <button className="login-btn" type="button" onClick={usePasskey} disabled={disabled || busy}>
          {t("access.signin.password.confirmPasskey")}
        </button>
      )}
      <button
        className="login-btn"
        type="submit"
        disabled={disabled || busy || login.trim() === "" || pw === "" || (needOtp && otp.trim() === "")}
      >
        {t("access.signin.signIn")}
      </button>
      {/* Below the button, not beside the field: see OtpStepFields. */}
      {needOtp && <p className="login-hint">{t("access.signin.password.otpHint")}</p>}
      <p className="login-hint">{t("access.signin.password.forgot")}</p>
    </form>
  );
}

// PasskeyGateForm signs in with a discoverable passkey: the browser offers
// the accounts this site has passkeys for; nothing is typed. The challenge is
// bound to this browser and used once.
// The fields carry the name, id and autocomplete password managers look for:
// 1Password and Bitwarden pick a field mostly by its name and id, and
// autocomplete="one-time-code" alone did not stop them filling the login
// into an unnamed code field.

/** The first step: the login and the password. */
export function PasswordStepFields({
  login,
  pw,
  onLogin,
  onPw,
  disabled,
}: {
  login: string;
  pw: string;
  onLogin: (v: string) => void;
  onPw: (v: string) => void;
  disabled: boolean;
}) {
  const t = useAccessT();
  return (
    <>
      <input
        className="login-input"
        id="username"
        name="username"
        aria-label={t("access.signin.password.login")}
        placeholder={t("access.signin.password.login")}
        autoComplete="username"
        autoCapitalize="off"
        spellCheck={false}
        value={login}
        onChange={(e) => onLogin(e.target.value)}
        disabled={disabled}
      />
      <input
        className="login-input"
        id="current-password"
        name="password"
        type="password"
        aria-label={t("access.signin.password.password")}
        placeholder={t("access.signin.password.password")}
        autoComplete="current-password"
        value={pw}
        onChange={(e) => onPw(e.target.value)}
        disabled={disabled}
      />
    </>
  );
}

/** The second step: the one-time code alone. A hidden username field keeps
 *  the login on the form, so a password manager knows which saved login the
 *  code belongs to. The field is text, not numeric: a recovery code has
 *  letters. Nothing on or next to the field may say "recovery" or "backup"
 *  in English: Bitwarden reads the field's label, placeholder and the text
 *  of its sibling elements up to the next button or input, and refuses to
 *  treat a field as a one-time-code field when it finds either word, whatever
 *  its autocomplete says. So the hint about recovery codes is rendered by the
 *  form, after the submit button. */
export function OtpStepFields({
  login,
  otp,
  onOtp,
  onRestart,
  disabled,
}: {
  login: string;
  otp: string;
  onOtp: (v: string) => void;
  onRestart: () => void;
  disabled: boolean;
}) {
  const t = useAccessT();
  return (
    <>
      <input hidden readOnly name="username" autoComplete="username" value={login} />
      <p className="login-sub">
        {t.rich("access.signin.password.signingInAs", { login: <strong>{login}</strong> })}{" "}
        <button type="button" className="login-link" onClick={onRestart} disabled={disabled}>
          {t("access.signin.password.anotherAccount")}
        </button>
      </p>
      <input
        className="login-input"
        id="one-time-code"
        name="one-time-code"
        aria-label={t("access.signin.password.otpLabel")}
        placeholder="123456"
        autoComplete="one-time-code"
        autoCapitalize="off"
        spellCheck={false}
        value={otp}
        onChange={(e) => onOtp(e.target.value)}
        autoFocus
        disabled={disabled}
      />
    </>
  );
}

function PasskeyGateForm({ gate, disabled, next }: { gate: LoginGate; disabled: boolean; next: string }) {
  const t = useAccessT();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const signIn = async () => {
    setBusy(true);
    setError("");
    const begin = await passkeyLoginBegin(gate.name);
    if (!begin.ok) {
      setBusy(false);
      setError(passwordRefusalText(begin.refusal, t));
      return;
    }
    let answer = null;
    try {
      answer = await assertPasskey(begin.data);
    } catch {
      answer = null;
    }
    if (!answer) {
      setBusy(false);
      setError(passwordRefusalText({ code: "passkey_cancelled" }, t));
      return;
    }
    const r = await passkeyLoginComplete(gate.name, answer);
    setBusy(false);
    if (r.ok) {
      window.location.href = next;
      return;
    }
    setError(
      r.refusal.code === "invalid_credentials"
        ? t("access.signin.passkey.notAccepted")
        : passwordRefusalText(r.refusal, t),
    );
  };
  if (!passkeysSupported()) {
    return <p className="login-sub">{t("access.signin.passkey.unsupported", { label: gate.label })}</p>;
  }
  return (
    <div aria-label={gate.label}>
      <button className="login-btn" type="button" onClick={signIn} disabled={disabled || busy}>
        {gate.label === gate.name ? t("access.signin.passkey.signIn") : gate.label}
      </button>
      {error && (
        <p className="login-error" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}

export default function LoginView() {
  const t = useAccessT();
  const [config, setConfig] = useState<LoginConfig | null>(null);
  const oauth = appSignInRequest(window.location.search);
  // An app sign-in continues to its authorize step; otherwise a safe ?next=
  // path on this UI (the device-approval page), else /ui.
  const next = oauth ? afterSignInHref(oauth) : signedInDestination(window.location.search);

  useEffect(() => {
    let live = true;
    const q = oauth ? "?" + new URLSearchParams({ oauth }).toString() : "";
    fetch("/ui/login-config.json" + q, { credentials: "same-origin" })
      .then((r) => (r.ok ? r.json() : null))
      .then((raw) => {
        if (live) setConfig(parseLoginConfig(raw));
      })
      .catch(() => {
        if (live) setConfig(parseLoginConfig(null));
      });
    return () => {
      live = false;
    };
  }, [oauth]);

  // A browser already signed in goes straight back to the authorize step: the
  // cookie did not travel on the app's cross-site navigation here
  // (SameSite=Strict), but it does on this same-site one. Not with a session
  // from a gate the app does not accept: authorize would refuse it, so the
  // page offers the app's own gates instead. Waits for the config, which
  // names them.
  const [otherGate, setOtherGate] = useState(false);
  useEffect(() => {
    if (!oauth || config === null || config.app?.signInAgain) return;
    let storage: Storage | null = null;
    try {
      storage = window.sessionStorage;
    } catch {
      storage = null;
    }
    fetch("/v1/_me", { credentials: "same-origin" })
      .then(async (r) => {
        if (!r.ok) return;
        const me = (await r.json().catch(() => null)) as { auth?: { gate?: unknown } } | null;
        const gate = typeof me?.auth?.gate === "string" ? me.auth.gate : "";
        if (!appAcceptsGate(config.app?.allowedGates ?? null, gate)) {
          setOtherGate(true);
          return;
        }
        if (mayAutoContinue(oauth, storage)) window.location.href = next;
      })
      .catch(() => {});
  }, [oauth, next, config]);

  // postMessage login handoff: accept a bearer from an ALLOWED first-party
  // origin and exchange it for a session. The origin pin is the login-CSRF
  // guard — an unlisted page's message is ignored, so no site can force this
  // browser to adopt an attacker's token.
  useEffect(() => {
    const allowed = config?.origins ?? [];
    if (allowed.length === 0) return;
    const onMessage = async (e: MessageEvent) => {
      if (!allowed.includes(e.origin)) return;
      const d = e.data as { type?: string; token?: unknown } | null;
      if (!d || d.type !== "loomcycle.login" || typeof d.token !== "string") return;
      if ((await signInWithToken(d.token)) === "") {
        // ack the opener so it can stop retrying / avoid the URL fallback.
        try {
          (e.source as Window | null)?.postMessage({ type: "loomcycle.login.ok" }, e.origin);
        } catch {
          /* opener gone — harmless */
        }
        window.location.href = next;
      }
    };
    window.addEventListener("message", onMessage);
    return () => window.removeEventListener("message", onMessage);
  }, [config, next]);

  const tokenGate = config?.gates.find((g) => g.kind === "token");
  const passwordGates = config?.gates.filter((g) => g.kind === "password") ?? [];
  const redirectGates = config?.gates.filter((g) => REDIRECT_GATE_KINDS.includes(g.kind)) ?? [];
  const headerGates = config?.gates.filter((g) => g.kind === "header") ?? [];
  const passkeyGates = config?.gates.filter((g) => g.kind === "passkey") ?? [];
  const blocked = config?.sessionRefused ?? "";
  const anotherAccount = asksAnotherAccount(window.location.search);
  const returned = redirectLoginError(new URLSearchParams(window.location.search).get("error") ?? "", t);

  useAppTheme(config === null ? null : (config.app?.uiTheme ?? ""));

  return (
    <div {...brandedPage(config?.app ?? null)}>
      <div {...brandedCard(config?.app ?? null)}>
        <AppThrough app={config?.app ?? null} />
        {config?.app?.logoUrl && <AppBrand app={config.app} />}
        <h1 className="login-title">{t("access.signin.login.title")}</h1>
        {config?.app && (
          <p className="login-sub">
            {config.app.destination
              ? t.rich("access.signin.login.toAppAt", {
                  app: <strong>{config.app.label}</strong>,
                  destination: config.app.destination,
                })
              : t.rich("access.signin.login.toApp", { app: <strong>{config.app.label}</strong> })}
          </p>
        )}
        {config?.app?.signInAgain && (
          <p className="login-sub" role="status">
            {t("access.signin.login.appNeedsNewSignIn", { app: config.app.label })}
          </p>
        )}
        {otherGate && config?.app && (
          <p className="login-sub" role="status">
            {t("access.signin.login.appNeedsOtherGate", { app: config.app.label })}
          </p>
        )}
        {blocked && (
          <p className="login-error" role="alert">
            {refusalMessage(blocked, t)}
          </p>
        )}
        {config === null && <p className="login-sub">{t("access.signin.loading")}</p>}
        {returned && !blocked && (
          <p className="login-error" role="alert">
            {returned}
          </p>
        )}
        {redirectGates.map((g) =>
          blocked ? (
            <button key={g.name} className="login-btn" type="button" disabled>
              {g.label}
            </button>
          ) : (
            <a key={g.name} className="login-btn" href={redirectLoginHref(g.name, appReturnTo(oauth), false, anotherAccount)}>
              {g.label}
            </a>
          ),
        )}
        {headerGates.map((g) => (
          <HeaderGateForm key={g.name} gate={g} disabled={blocked !== ""} next={next} />
        ))}
        {passkeyGates.map((g) => (
          <PasskeyGateForm key={g.name} gate={g} disabled={blocked !== ""} next={next} />
        ))}
        {passwordGates.map((g) => (
          <PasswordGateForm key={g.name} gate={g} disabled={blocked !== ""} next={next} />
        ))}
        {tokenGate && <TokenGateForm gate={tokenGate} disabled={blocked !== ""} next={next} />}
        {config !== null &&
          !tokenGate &&
          passwordGates.length === 0 &&
          redirectGates.length === 0 &&
          headerGates.length === 0 &&
          passkeyGates.length === 0 && (
          <p className="login-sub">
            {config.gates.length === 0
              ? t("access.signin.login.noGates")
              : t("access.signin.login.unknownGates", { gates: config.gates.map((g) => g.label).join(", ") })}
          </p>
        )}
      </div>
    </div>
  );
}
