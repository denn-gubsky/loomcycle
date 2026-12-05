import { useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import { type TotpEnrolment } from "../lib/passwordGate";
import { useAccessT } from "../i18n/access";

// Pieces the password gate's pages share: the authenticator enrolment block
// and the one-time display of recovery codes.

/** The secret to add to an authenticator app, and the field for its first
 *  code. The otpauth link opens an authenticator on a phone; on a computer
 *  the person types the secret into the app. */
export function TotpEnrolBlock({
  totp,
  code,
  onCode,
  disabled,
}: {
  totp: TotpEnrolment;
  code: string;
  onCode: (v: string) => void;
  disabled?: boolean;
}) {
  const t = useAccessT();
  return (
    <fieldset className="login-fieldset">
      <legend>{t("access.signin.totp.legend")}</legend>
      <p className="login-sub">
        {t.rich("access.signin.totp.intro", {
          link: <a href={totp.otpauth_uri}>{t("access.signin.totp.link")}</a>,
        })}
      </p>
      <code className="login-secret" aria-label={t("access.signin.totp.key")}>
        {totp.secret.replace(/(.{4})/g, "$1 ").trim()}
      </code>
      <input
        className="login-input"
        id="one-time-code"
        name="one-time-code"
        inputMode="numeric"
        autoComplete="one-time-code"
        aria-label={t("access.signin.totp.code")}
        placeholder="123456"
        value={code}
        maxLength={6}
        onChange={(e) => onCode(e.target.value.replace(/\D/g, ""))}
        disabled={disabled}
      />
    </fieldset>
  );
}

/** Recovery codes, shown once: each signs in once in place of an
 *  authenticator code. */
export function RecoveryCodes({ codes, onDone }: { codes: string[]; onDone: () => void }) {
  const t = useAccessT();
  const [saved, setSaved] = useState(false);
  return (
    <div>
      <h2 className="login-title">{t("access.signin.recovery.title")}</h2>
      <p className="login-sub">{t("access.signin.recovery.intro")}</p>
      <ul className="login-codes">
        {codes.map((c) => (
          <li key={c}>
            <code>{c}</code>
          </li>
        ))}
      </ul>
      <label className="login-check">
        <input type="checkbox" checked={saved} onChange={(e) => setSaved(e.target.checked)} />{" "}
        {t("access.signin.recovery.saved")}
      </label>
      <button className="login-btn" type="button" disabled={!saved} onClick={onDone}>
        {t("access.signin.continue")}
      </button>
    </div>
  );
}

/** After a reset: the passkeys still on the account. A reset ends every
 *  sign-in but removes no passkey, so one added by someone who knew the old
 *  password would survive it. */
type NamedPasskey = { name: string; created_at: string; used_for_reset?: boolean };

function PasskeyList({ passkeys }: { passkeys: NamedPasskey[] }) {
  const t = useAccessT();
  const fmt = useFormat();
  return (
    <ul className="login-codes">
      {passkeys.map((k, i) => (
        <li key={`${k.name}-${i}`}>
          <strong>{k.name || t("access.signin.resetPasskeys.unnamed")}</strong> —{" "}
          {t("access.signin.resetPasskeys.added", { date: fmt.dateTime(k.created_at) })}
          {k.used_for_reset && t("access.signin.resetPasskeys.usedForReset")}
        </li>
      ))}
    </ul>
  );
}

export function ResetPasskeys({
  passkeys,
  removed,
  onDone,
}: {
  passkeys: NamedPasskey[];
  removed: NamedPasskey[];
  onDone: () => void;
}) {
  const t = useAccessT();
  return (
    <div>
      <h2 className="login-title">{t("access.signin.resetPasskeys.title")}</h2>
      <p className="login-sub">{t("access.signin.resetPasskeys.done")}</p>
      {removed.length > 0 && (
        <>
          <p className="login-sub">{t("access.signin.resetPasskeys.removed")}</p>
          <PasskeyList passkeys={removed} />
        </>
      )}
      {passkeys.length > 0 && (
        <>
          <p className="login-sub">{t("access.signin.resetPasskeys.kept")}</p>
          <PasskeyList passkeys={passkeys} />
        </>
      )}
      <button className="login-btn" type="button" onClick={onDone}>
        {t("access.signin.continue")}
      </button>
    </div>
  );
}

/** A password field with a confirmation, checked against the policy's length
 *  before the server sees it. */
export function NewPasswordFields({
  value,
  confirm,
  onValue,
  onConfirm,
  min,
  disabled,
}: {
  value: string;
  confirm: string;
  onValue: (v: string) => void;
  onConfirm: (v: string) => void;
  min: number;
  disabled?: boolean;
}) {
  const t = useAccessT();
  return (
    <>
      <input
        className="login-input"
        type="password"
        name="new-password"
        autoComplete="new-password"
        aria-label={t("access.signin.newPassword.label")}
        placeholder={t("access.signin.newPassword.placeholder", { min })}
        value={value}
        onChange={(e) => onValue(e.target.value)}
        disabled={disabled}
      />
      <input
        className="login-input"
        type="password"
        name="new-password-confirm"
        autoComplete="new-password"
        aria-label={t("access.signin.newPassword.repeat")}
        placeholder={t("access.signin.newPassword.repeat")}
        value={confirm}
        onChange={(e) => onConfirm(e.target.value)}
        disabled={disabled}
      />
      <p className="login-hint">{t("access.signin.newPassword.hint")}</p>
    </>
  );
}

/** Whether a new password is ready to send. */
export function passwordReady(value: string, confirm: string, min: number): boolean {
  return [...value].length >= min && value === confirm;
}
