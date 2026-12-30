import { useEffect, useState } from "react";
import { NewPasswordFields, RecoveryCodes, ResetPasskeys, TotpEnrolBlock, passwordReady } from "../components/PasswordGateParts";
import {
  type Refusal,
  type ResetInfo,
  type ResetPasskey,
  codeFromHash,
  completeReset,
  forgetHash,
  minLength,
  refusalText,
  resetInfo,
} from "../lib/passwordGate";
import { withPasskeyStepUp } from "../lib/passkeys";
import { type AppBranding, appFromSearch, brandedCard, brandedPage, parseAppBranding } from "../lib/appBranding";
import { themeFromAddress, useAppTheme } from "../lib/appTheme";
import { AppBrand, AppThrough } from "../components/AppBrand";
import { useAccessT } from "../i18n/access";

// ResetView is loomcycle's page for a password reset link
// (https://<server>/ui/reset#lcr_…). An account with an authenticator also
// gives a code from it (or a recovery code), and an account with a passkey
// confirms with the passkey: the link alone does not pass the second factor,
// and such an account is offered no new authenticator. Completing it signs this browser in and every other session
// of the account out.
export default function ResetView() {
  const t = useAccessT();
  const [code] = useState(() => codeFromHash(window.location.hash));
  // The app the link is for (?app=): the server answers its branding with
  // the link's info, or nothing.
  const [appId] = useState(() => appFromSearch(window.location.search));
  const [app, setApp] = useState<AppBranding | null>(null);
  // The link's ?ui_theme=, kept once the server says it knows the app.
  const [linkTheme] = useState(() => themeFromAddress(window.location.pathname, window.location.search));
  const [info, setInfo] = useState<ResetInfo | null>(null);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const [pw, setPw] = useState("");
  const [pw2, setPw2] = useState("");
  const [otp, setOtp] = useState("");
  const [addTotp, setAddTotp] = useState(false);
  const [totpCode, setTotpCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState<{
    redirect: string;
    codes: string[];
    passkeys: ResetPasskey[];
    removed: ResetPasskey[];
  } | null>(null);

  useEffect(() => {
    forgetHash();
    if (!code) {
      setRefusal({ code: "link_invalid" });
      return;
    }
    resetInfo(code, appId).then((r) => {
      if (r.ok) {
        setInfo(r.data);
        setApp(parseAppBranding(r.data.app));
        setAddTotp(r.data.require_mfa && !r.data.has_totp);
      } else {
        setRefusal(r.refusal);
      }
    });
  }, [code, appId]);

  useAppTheme(info === null && refusal === null ? null : app ? linkTheme : "");

  if (done) {
    // Recovery codes first (shown once), then the passkeys to check.
    const next = () =>
      done.passkeys.length + done.removed.length > 0
        ? setDone({ ...done, codes: [] })
        : window.location.assign(done.redirect);
    return (
      <div {...brandedPage(app)}>
        <div {...brandedCard(app)}>
          <AppThrough app={app} />
          {done.codes.length > 0 ? (
            <RecoveryCodes codes={done.codes} onDone={next} />
          ) : (
            <ResetPasskeys
              passkeys={done.passkeys}
              removed={done.removed}
              onDone={() => window.location.assign(done.redirect)}
            />
          )}
        </div>
      </div>
    );
  }

  const enrolling = addTotp && !!info?.totp;
  const withMFA = !!info?.has_totp || !!info?.has_passkey || enrolling;
  const min = info ? minLength(info, withMFA) : 15;
  const ready =
    !!info &&
    passwordReady(pw, pw2, min) &&
    (!info.has_totp || !!info.has_passkey || otp.trim() !== "") &&
    (!enrolling || totpCode.length === 6);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!info || !ready) return;
    setBusy(true);
    setRefusal(null);
    const r = await withPasskeyStepUp((webauthn) =>
      completeReset({
        code,
        password: pw,
        otp: info.has_totp && !webauthn ? otp : undefined,
        webauthn,
        totp_enrolment: enrolling ? info.totp?.enrolment : undefined,
        totp_code: enrolling ? totpCode : undefined,
      }),
    );
    setBusy(false);
    if (!r.ok) {
      setRefusal(r.refusal);
      return;
    }
    const codes = r.data.recovery_codes ?? [];
    const passkeys = r.data.passkeys ?? [];
    const removed = r.data.removed_passkeys ?? [];
    if (codes.length === 0 && passkeys.length === 0 && removed.length === 0)
      window.location.assign(r.data.redirect || "/ui/");
    else setDone({ redirect: r.data.redirect || "/ui/", codes, passkeys, removed });
  };

  return (
    <div {...brandedPage(app)}>
      <form {...brandedCard(app)} onSubmit={submit}>
        <AppThrough app={app} />
        {app && <AppBrand app={app} />}
        <h1 className="login-title">{t("access.signin.reset.title")}</h1>
        {refusal && (
          <p className="login-error" role="alert">
            {refusalText(refusal, t)}
          </p>
        )}
        {info === null && !refusal && <p className="login-sub">{t("access.signin.loading")}</p>}
        {info && (
          <>
            {info.login && (
              <p className="login-sub">
                {t.rich("access.signin.reset.for", { login: <strong>{info.login}</strong> })}
              </p>
            )}
            <NewPasswordFields value={pw} confirm={pw2} onValue={setPw} onConfirm={setPw2} min={min} disabled={busy} />
            {info.has_passkey && <p className="login-sub">{t("access.signin.confirmWithPasskey")}</p>}
            {info.has_totp && (
              <input
                className="login-input"
                name="one-time-code"
                autoComplete="one-time-code"
                aria-label={t("access.signin.codeLabel")}
                placeholder={t("access.signin.codePlaceholder")}
                value={otp}
                onChange={(e) => setOtp(e.target.value)}
                disabled={busy}
              />
            )}
            {!info.has_totp && !info.require_mfa && info.totp && (
              <label className="login-check">
                <input type="checkbox" checked={addTotp} onChange={(e) => setAddTotp(e.target.checked)} />{" "}
                {t("access.signin.reset.addTotp")}
              </label>
            )}
            {enrolling && info.totp && (
              <TotpEnrolBlock totp={info.totp} code={totpCode} onCode={setTotpCode} disabled={busy} />
            )}
            <button className="login-btn" type="submit" disabled={busy || !ready}>
              {t("access.signin.reset.submit")}
            </button>
            {/* After the button: text beside the code field must not say "recovery" (LoginView OtpStepFields). */}
            {info.has_totp && <p className="login-hint">{t("access.signin.password.otpHint")}</p>}
          </>
        )}
      </form>
    </div>
  );
}
