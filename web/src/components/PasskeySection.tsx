import { useEffect, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import { useAccessT } from "../i18n/access";
import { type Refusal, refusalText } from "../lib/passwordGate";
import {
  type PasskeyInfo,
  type StepUp,
  createPasskey,
  listPasskeys,
  passkeysSupported,
  registerBegin,
  registerFinish,
  removePasskey,
  withPasskeyStepUp,
} from "../lib/passkeys";

// PasskeySection lists the signed-in person's passkeys and adds or removes
// one (RFC FA P6). Each change re-authenticates in its own request: on a
// password account the current password (and the code or passkey a sign-in
// would ask for) — the parent's "confirm it is you" fields, handed in as
// stepUp; on a passkey account the browser prompts for one of its passkeys;
// on an identity-provider account the sign-in itself must be recent.
export default function PasskeySection({ stepUp, onChanged }: { stepUp: () => StepUp; onChanged?: () => void }) {
  const t = useAccessT();
  const fmt = useFormat();
  const [keys, setKeys] = useState<PasskeyInfo[] | null>(null);
  const [available, setAvailable] = useState(true);
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const [notice, setNotice] = useState("");

  const load = () =>
    listPasskeys().then((r) => {
      if (r.ok) {
        setKeys(r.data.passkeys);
        setAvailable(r.data.available);
      } else setRefusal(r.refusal);
    });
  useEffect(() => {
    load();
  }, []);

  const add = async () => {
    setBusy(true);
    setRefusal(null);
    setNotice("");
    const begin = await withPasskeyStepUp((webauthn) => registerBegin({ ...stepUp(), webauthn }));
    if (!begin.ok) {
      setBusy(false);
      setRefusal(begin.refusal);
      return;
    }
    let answer = null;
    try {
      answer = await createPasskey(begin.data);
    } catch {
      answer = null;
    }
    if (!answer) {
      setBusy(false);
      setRefusal({ code: "passkey_cancelled" });
      return;
    }
    const r = await registerFinish({ ...answer, name: name.trim() || "Passkey" });
    setBusy(false);
    if (!r.ok) {
      setRefusal(r.refusal);
      return;
    }
    setName("");
    setNotice(t("access.account.passkeys.added"));
    load();
    onChanged?.();
  };

  const remove = async (id: string) => {
    setBusy(true);
    setRefusal(null);
    setNotice("");
    const r = await withPasskeyStepUp((webauthn) => removePasskey(id, { ...stepUp(), webauthn }));
    setBusy(false);
    if (r.ok) {
      setNotice(t("access.account.passkeys.removed"));
      load();
      onChanged?.();
    } else setRefusal(r.refusal);
  };

  // The account page's pane carries the title; this is its body.
  if (!passkeysSupported()) return null;
  return (
    <>
      {!available && <p className="settings-muted">{t("access.account.passkeys.unavailable")}</p>}
      {refusal && (
        <div className="settings-error" role="alert">
          {refusalText(refusal, t)}
        </div>
      )}
      {notice && (
        <div className="settings-flash" role="status">
          {notice}
        </div>
      )}
      <div className="console-section-label">{t("access.account.passkeys.yours")}</div>
      {keys && keys.length === 0 && (
        <p className="settings-help">{t("access.account.passkeys.none")}</p>
      )}
      {keys && keys.length > 0 && (
        <table className="settings-table account-passkeys">
          <tbody>
            {keys.map((k) => (
              <tr key={k.id}>
                <td>
                  <strong>{k.name}</strong>
                  {k.flagged && (
                    <div className="settings-warning">{t("access.account.passkeys.flagged")}</div>
                  )}
                </td>
                <td className="settings-muted">
                  {k.last_used_at
                    ? t("access.account.passkeys.addedOnUsed", {
                        date: fmt.date(k.created_at),
                        used: fmt.date(k.last_used_at),
                      })
                    : t("access.account.passkeys.addedOn", { date: fmt.date(k.created_at) })}
                </td>
                <td className="settings-row-actions">
                  <button className="console-btn" type="button" disabled={busy} onClick={() => remove(k.id)}>
                    {t("access.account.passkeys.remove")}
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {available && (
        <>
          <div className="console-section-label">{t("access.account.passkeys.addOne")}</div>
          <div className="account-form">
            <input
              className="login-input"
              aria-label={t("access.account.passkeys.name")}
              placeholder={t("access.account.passkeys.namePlaceholder")}
              value={name}
              onChange={(e) => setName(e.target.value)}
              disabled={busy}
            />
            <div className="account-actions">
              <button className="console-btn console-primary" type="button" disabled={busy} onClick={add}>
                {t("access.account.passkeys.add")}
              </button>
            </div>
          </div>
        </>
      )}
    </>
  );
}
