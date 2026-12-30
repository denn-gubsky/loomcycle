import { useEffect, useState } from "react";
import { NewPasswordFields, RecoveryCodes, TotpEnrolBlock, passwordReady } from "../components/PasswordGateParts";
import {
  type InviteInfo,
  type Refusal,
  codeFromHash,
  forgetHash,
  inviteInfo,
  minLength,
  redeemInvite,
  refusalText,
} from "../lib/passwordGate";
import { withPasskeyStepUp } from "../lib/passkeys";
import { type AppBranding, appFromSearch, brandedCard, brandedPage, parseAppBranding } from "../lib/appBranding";
import { themeFromAddress, useAppTheme } from "../lib/appTheme";
import { AppBrand, AppThrough } from "../components/AppBrand";
import { useAccessT } from "../i18n/access";

// InviteView is loomcycle's own page for an invitation link
// (https://<server>/ui/invite#lci_…): the person chooses a login (or takes the
// one the invitation names), sets a password and, when the sign-in requires
// it, adds an authenticator. The code is read from the fragment and sent in a
// POST body; the address bar forgets it straight away.
export default function InviteView() {
  const t = useAccessT();
  const [code] = useState(() => codeFromHash(window.location.hash));
  // The app the link is for (?app=): the server answers its branding with
  // the link's info, or nothing.
  const [appId] = useState(() => appFromSearch(window.location.search));
  const [app, setApp] = useState<AppBranding | null>(null);
  // The link's ?ui_theme=, kept once the server says it knows the app.
  const [linkTheme] = useState(() => themeFromAddress(window.location.pathname, window.location.search));
  const [info, setInfo] = useState<InviteInfo | null>(null);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const [login, setLogin] = useState("");
  const [pw, setPw] = useState("");
  const [pw2, setPw2] = useState("");
  const [addTotp, setAddTotp] = useState(false);
  const [totpCode, setTotpCode] = useState("");
  const [otp, setOtp] = useState("");
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState<{ redirect: string; codes: string[] } | null>(null);

  useEffect(() => {
    forgetHash();
    if (!code) {
      setRefusal({ code: "link_invalid" });
      return;
    }
    inviteInfo(code, appId).then((r) => {
      if (r.ok) {
        setInfo(r.data);
        setApp(parseAppBranding(r.data.app));
        setLogin(r.data.login || r.data.email || "");
        setAddTotp(r.data.require_mfa);
      } else {
        setRefusal(r.refusal);
      }
    });
  }, [code, appId]);

  useAppTheme(info === null && refusal === null ? null : app ? linkTheme : "");

  if (done) {
    const go = () => window.location.assign(done.redirect);
    return (
      <div {...brandedPage(app)}>
        <div {...brandedCard(app)}>
          <AppThrough app={app} />
          {done.codes.length > 0 ? <RecoveryCodes codes={done.codes} onDone={go} /> : null}
          {done.codes.length === 0 && (
            <>
              <h1 className="login-title">{t("access.signin.invite.signedIn")}</h1>
              <button className="login-btn" type="button" onClick={go}>
                {t("access.signin.continue")}
              </button>
            </>
          )}
        </div>
      </div>
    );
  }

  const withMFA = addTotp && !!info?.totp;
  const min = info ? minLength(info, withMFA) : 15;
  const ready = !!info && login.trim() !== "" && passwordReady(pw, pw2, min) && (!withMFA || totpCode.length === 6);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!info || !ready) return;
    setBusy(true);
    setRefusal(null);
    // An invite to an existing passkey account confirms that passkey.
    const r = await withPasskeyStepUp((webauthn) =>
      redeemInvite({
        code,
        login,
        password: pw,
        webauthn,
        otp: info.has_totp && !webauthn ? otp : undefined,
        totp_enrolment: withMFA ? info.totp?.enrolment : undefined,
        totp_code: withMFA ? totpCode : undefined,
      }),
    );
    setBusy(false);
    if (r.ok) setDone({ redirect: r.data.redirect || "/ui/", codes: r.data.recovery_codes ?? [] });
    else setRefusal(r.refusal);
  };

  return (
    <div {...brandedPage(app)}>
      <form {...brandedCard(app)} onSubmit={submit}>
        <AppThrough app={app} />
        {app && <AppBrand app={app} />}
        <h1 className="login-title">{t("access.signin.invite.title")}</h1>
        {refusal && (
          <p className="login-error" role="alert">
            {refusalText(refusal, t)}
          </p>
        )}
        {info === null && !refusal && <p className="login-sub">{t("access.signin.loading")}</p>}
        {info && (
          <>
            <input
              className="login-input"
              aria-label={t("access.signin.password.login")}
              placeholder={t("access.signin.invite.loginPlaceholder")}
              autoComplete="username"
              value={login}
              readOnly={!!info.login}
              onChange={(e) => setLogin(e.target.value)}
              disabled={busy}
            />
            <NewPasswordFields value={pw} confirm={pw2} onValue={setPw} onConfirm={setPw2} min={min} disabled={busy} />
            {info.has_passkey && <p className="login-sub">{t("access.signin.confirmWithPasskey")}</p>}
            {info.has_totp && (
              <input
                className="login-input"
                autoComplete="one-time-code"
                aria-label={t("access.signin.codeLabel")}
                placeholder={t("access.signin.codePlaceholder")}
                value={otp}
                onChange={(e) => setOtp(e.target.value)}
                disabled={busy}
              />
            )}
            {!info.require_mfa && info.totp && (
              <label className="login-check">
                <input type="checkbox" checked={addTotp} onChange={(e) => setAddTotp(e.target.checked)} />{" "}
                {t("access.signin.invite.addTotp")}
              </label>
            )}
            {withMFA && info.totp && <TotpEnrolBlock totp={info.totp} code={totpCode} onCode={setTotpCode} disabled={busy} />}
            <button className="login-btn" type="submit" disabled={busy || !ready}>
              {t("access.signin.invite.submit")}
            </button>
          </>
        )}
      </form>
    </div>
  );
}
