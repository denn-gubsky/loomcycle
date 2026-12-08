import { type ReactNode, useEffect, useState } from "react";
import { NewPasswordFields, RecoveryCodes, TotpEnrolBlock, passwordReady } from "../components/PasswordGateParts";
import LinkedSignIns from "../components/LinkedSignIns";
import PasskeySection from "../components/PasskeySection";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { listIdentities } from "../lib/identityLinks";
import { type PasskeyAnswer, listPasskeys, passkeysSupported, withPasskeyStepUp } from "../lib/passkeys";
import {
  type AccountInfo,
  type Refusal,
  type TotpEnrolment,
  accountInfo,
  changePassword,
  refusalText,
  totpBegin,
  totpConfirm,
  totpRemove,
} from "../lib/passwordGate";
import { type AccessT, useAccessT } from "../i18n/access";

// AccountView (/account) is the signed-in person's own account, as the
// two-pane console of the other pages: its parts on the left (password,
// authenticator app, passkeys, sign-in methods), the selected one on the right.
//
// A password-gate account changes its password, adds or replaces the
// authenticator app, removes it where the sign-in allows, and adds or removes
// passkeys. Every change asks for the current password again (and the second
// factor a sign-in would ask for: a code, or the passkey the browser is
// prompted for), so the parts that change something show those fields. Changing
// the password signs out every other browser of the account. A session from an
// identity provider or a passkey has no password: it manages its passkeys and
// linked sign-ins.

export type AccountPart = "password" | "totp" | "passkeys" | "methods";

function partLabel(t: AccessT, p: AccountPart): string {
  return t(`access.account.part.${p}`);
}

const LS_SELECTED = "loomcycle.account.selected";

// The parts an account has: a password account all four, any other the two
// that need no password. Passkeys only where the browser can make one.
export function accountParts(hasPassword: boolean, passkeys: boolean): AccountPart[] {
  const parts: AccountPart[] = hasPassword ? ["password", "totp"] : [];
  if (passkeys) parts.push("passkeys");
  parts.push("methods");
  return parts;
}

export default function AccountView() {
  const t = useAccessT();
  const [info, setInfo] = useState<AccountInfo | null>(null);
  const [noPassword, setNoPassword] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const [notice, setNotice] = useState("");
  const [current, setCurrent] = useState("");
  const [otp, setOtp] = useState("");
  const [pw, setPw] = useState("");
  const [pw2, setPw2] = useState("");
  const [enrol, setEnrol] = useState<TotpEnrolment | null>(null);
  const [enrolCode, setEnrolCode] = useState("");
  const [codes, setCodes] = useState<string[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [passkeyCount, setPasskeyCount] = useState<number | null>(null);
  // Whether this server offers passkeys at all; null until known.
  const [passkeysOn, setPasskeysOn] = useState<boolean | null>(null);
  const [methodCount, setMethodCount] = useState<number | null>(null);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.account.collapsed.tree");
  // Back from linking an identity provider (?linked= / ?link_error=), the page
  // opens on the sign-in methods, where the outcome shows.
  const [picked, setPicked] = useState<AccountPart | null>(() => {
    const q = new URLSearchParams(window.location.search);
    if (q.has("linked") || q.has("link_error")) return "methods";
    return (localStorage.getItem(LS_SELECTED) as AccountPart | null) ?? null;
  });

  const load = () =>
    accountInfo().then((r) => {
      if (r.ok) setInfo(r.data);
      else {
        // An identity-provider or passkey session has no password to manage.
        setNoPassword(true);
        setRefusal(r.refusal);
      }
    });
  const loadCounts = () => {
    listPasskeys()
      .then((r) => {
        setPasskeyCount(r.ok ? r.data.passkeys.length : null);
        setPasskeysOn(r.ok ? r.data.available : null);
      })
      .catch(() => setPasskeyCount(null));
    fetch("/v1/_me", { credentials: "same-origin" })
      .then((r) => (r.ok ? r.json() : null))
      .then(async (p: { subject?: string } | null) => {
        if (!p?.subject) return;
        const r = await listIdentities(p.subject);
        if (r.ok) setMethodCount((r.data.identities ?? []).length);
      })
      .catch(() => {});
  };
  useEffect(() => {
    load();
    loadCounts();
  }, []);

  const loaded = info !== null || noPassword;
  const parts = accountParts(info !== null, passkeysSupported());
  const selected: AccountPart = picked && parts.includes(picked) ? picked : parts[0];
  const select = (p: AccountPart) => {
    setPicked(p);
    localStorage.setItem(LS_SELECTED, p);
    setRefusal(null);
    setNotice("");
  };

  const min = info?.has_totp ? 8 : 15;
  const run = async (f: (webauthn?: PasskeyAnswer) => Promise<{ ok: boolean; refusal?: Refusal }>, ok: string) => {
    setBusy(true);
    setRefusal(null);
    setNotice("");
    const r = (await withPasskeyStepUp(f as never)) as { ok: true } | { ok: false; refusal: Refusal };
    setBusy(false);
    if (r.ok) {
      setNotice(ok);
      setCurrent("");
      setOtp("");
      setPw("");
      setPw2("");
      load();
    } else {
      setRefusal(r.refusal);
    }
  };

  const marks = (p: AccountPart) => {
    if (p === "passkeys" && passkeysOn === false && passkeyCount === 0) {
      return <span className="console-mark">{t("access.account.mark.off")}</span>;
    }
    if (p === "totp" && info) {
      return info.has_totp ? (
        <span className="console-mark">{t("access.account.mark.setUp")}</span>
      ) : (
        <span className="console-mark console-mark-warn">{t("access.account.mark.notSetUp")}</span>
      );
    }
    return undefined;
  };
  const count = (p: AccountPart) => {
    const n =
      p === "passkeys" ? (passkeysOn === false && passkeyCount === 0 ? null : passkeyCount) : p === "methods" ? methodCount : null;
    return n === null ? undefined : <span className="etree-count">{n}</span>;
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">{loaded ? t("access.account.yourSignIn") : t("access.account.loadingTree")}</span>
        <div className="console-toolbar-actions">
          <CollapseButton label={t("access.account.listLabel")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("access.account.title")} onKeyDown={treeKeyDown}>
          {loaded &&
            parts.map((p) => (
              <TreeItem
                key={p}
                depth={0}
                expandable={false}
                expanded={false}
                onToggle={() => {}}
                selected={p === selected}
                onSelect={() => select(p)}
                tabbable={p === selected}
                name={partLabel(t, p)}
                marks={marks(p)}
                count={count(p)}
              />
            ))}
        </ul>
      </div>
    </div>
  );

  // The page's own messages show on the password and authenticator parts; the
  // passkey and sign-in panels report their own.
  const messages = (
    <>
      {refusal && !noPassword && (
        <div className="settings-error" role="alert">
          {refusalText(refusal, t)}
        </div>
      )}
      {notice && (
        <div className="settings-flash" role="status">
          {notice}
        </div>
      )}
    </>
  );

  const confirmFields = info && (
    <>
      <div className="console-section-label">{t("access.account.confirmItIsYou")}</div>
      <div className="account-form">
        <input
          className="login-input"
          type="password"
          autoComplete="current-password"
          aria-label={t("access.account.currentPassword")}
          placeholder={t("access.account.currentPassword")}
          value={current}
          onChange={(e) => setCurrent(e.target.value)}
        />
        {info.has_totp && (
          <input
            className="login-input"
            name="one-time-code"
            autoComplete="one-time-code"
            aria-label={t("access.account.codeLabel")}
            placeholder={t("access.account.codePlaceholder")}
            value={otp}
            onChange={(e) => setOtp(e.target.value)}
          />
        )}
      </div>
      {/* Outside the field's own container: text beside the code field must not say "recovery" (LoginView OtpStepFields). */}
      {info.has_totp && <p className="settings-muted">{t("access.signin.password.otpHint")}</p>}
    </>
  );

  let body: ReactNode = null;
  if (!loaded) body = <p className="settings-muted">{t("access.account.loading")}</p>;
  else if (selected === "password" && info) {
    body = (
      <>
        {messages}
        <MetaGrid
          rows={[
            [t("access.account.fact.signedInAs"), <strong key="l">{info.login}</strong>],
            [t("access.account.fact.signIn"), <code key="g">{info.gate}</code>],
            [t("access.account.fact.aChange"), t("access.account.fact.signsOutOthers")],
          ]}
        />
        {confirmFields}
        <div className="console-section-label">{t("access.account.newPassword")}</div>
        <div className="account-form">
          <NewPasswordFields value={pw} confirm={pw2} onValue={setPw} onConfirm={setPw2} min={min} disabled={busy} />
          <div className="account-actions">
            <button
              className="console-btn console-primary"
              type="button"
              disabled={busy || current === "" || !passwordReady(pw, pw2, min)}
              onClick={() =>
                run(
                  (webauthn) => changePassword(current, pw, otp, fetch, webauthn),
                  t("access.account.passwordChanged"),
                )
              }
            >
              {t("access.account.changePassword")}
            </button>
          </div>
        </div>
      </>
    );
  } else if (selected === "totp" && info) {
    body = codes ? (
      <div className="account-form account-codes">
        <RecoveryCodes
          codes={codes}
          onDone={() => {
            setCodes(null);
            load();
          }}
        />
      </div>
    ) : (
      <>
        {messages}
        <MetaGrid
          rows={[
            [
              t("access.account.fact.status"),
              info.has_totp ? t("access.account.totp.setUp") : t("access.account.totp.notSetUp"),
            ],
            [
              t("access.account.fact.recoveryCodes"),
              info.has_totp ? t("access.account.totp.codesLeft", { count: info.recovery_codes_left }) : null,
            ],
            [t("access.account.fact.required"), info.require_mfa ? t("access.account.totp.requiredYes") : null],
          ]}
        />
        {confirmFields}
        <div className="console-section-label">{enrol ? t("access.account.totp.addToApp") : t("access.account.totp.changeIt")}</div>
        <div className="account-form">
          {enrol && <TotpEnrolBlock totp={enrol} code={enrolCode} onCode={setEnrolCode} disabled={busy} />}
          <div className="account-actions">
            {!enrol && (
              <button
                className="console-btn console-primary"
                type="button"
                disabled={busy}
                onClick={async () => {
                  const r = await totpBegin();
                  if (r.ok) setEnrol(r.data);
                  else setRefusal(r.refusal);
                }}
              >
                {info.has_totp ? t("access.account.totp.replace") : t("access.account.totp.setUpButton")}
              </button>
            )}
            {enrol && (
              <>
                <button
                  className="console-btn console-primary"
                  type="button"
                  disabled={busy || current === "" || enrolCode.length !== 6}
                  onClick={async () => {
                    setBusy(true);
                    setRefusal(null);
                    const r = await withPasskeyStepUp((webauthn) =>
                      totpConfirm({ current_password: current, otp, enrolment: enrol.enrolment, code: enrolCode, webauthn }),
                    );
                    setBusy(false);
                    if (r.ok) {
                      setEnrol(null);
                      setEnrolCode("");
                      setCurrent("");
                      setOtp("");
                      setCodes(r.data.recovery_codes);
                    } else {
                      setRefusal(r.refusal);
                    }
                  }}
                >
                  {t("access.account.totp.confirm")}
                </button>
                <button
                  className="console-btn"
                  type="button"
                  disabled={busy}
                  onClick={() => {
                    setEnrol(null);
                    setEnrolCode("");
                  }}
                >
                  {t("access.account.cancel")}
                </button>
              </>
            )}
            {info.has_totp && !info.require_mfa && !enrol && (
              <button
                className="console-btn"
                type="button"
                disabled={busy || current === ""}
                onClick={() => run((webauthn) => totpRemove(current, otp, fetch, webauthn), t("access.account.totp.removed"))}
              >
                {t("access.account.totp.remove")}
              </button>
            )}
          </div>
        </div>
      </>
    );
  } else if (selected === "passkeys") {
    body = (
      <>
        {/* A server without passkeys can only list (and remove) old ones. */}
        {(passkeysOn !== false || (passkeyCount ?? 0) > 0) && confirmFields}
        <PasskeySection
          stepUp={() => (info ? { current_password: current, otp } : {})}
          onChanged={() => {
            load();
            loadCounts();
          }}
        />
      </>
    );
  } else if (selected === "methods") {
    body = <LinkedSignIns onChanged={loadCounts} />;
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("access.account.title")}</h2>
        <span className="settings-muted">
          {info ? (
            t.rich("access.account.subtitle.signedInAs", {
              login: <strong>{info.login}</strong>,
              gate: <code>{info.gate}</code>,
            })
          ) : noPassword ? (
            t("access.account.subtitle.noPassword")
          ) : (
            t("access.account.yourSignIn")
          )}
        </span>
      </div>
      <Splitter
        className="console-split"
        defaultLeftWidth={280}
        minLeftWidth={180}
        minRightWidth={420}
        storageKey="loomcycle.split.account"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("access.account.listLabel")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          <div className="console-detail">
            <DetailHeader crumbs={[{ label: t("access.account.title") }, { label: partLabel(t, selected) }]} />
            <div className="console-detail-body">{body}</div>
          </div>
        </div>
      </Splitter>
    </div>
  );
}
