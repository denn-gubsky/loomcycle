import { useEffect, useState } from "react";
import { type LoginGate, parseLoginConfig } from "../lib/uiSession";
import { REDIRECT_GATE_KINDS, redirectLoginHref } from "../lib/oidcGate";
import { type UserIdentity, linkErrorMessage, listIdentities, startLink, unlink } from "../lib/identityLinks";
import { useAccessT } from "../i18n/access";

interface Me {
  subject: string;
  gate: string;
}

// LinkedSignIns is the account page's "Sign-in methods" panel (RFC FA D14):
// the identities the signed-in user can sign in with, a way to link another
// identity provider account, and to unlink one. Linking needs a recent
// sign-in; when the server says so the panel offers "sign in again" through
// the gate in use, then the person clicks Link once more.
export default function LinkedSignIns({ onChanged }: { onChanged?: () => void } = {}) {
  const t = useAccessT();
  const [me, setMe] = useState<Me | null>(null);
  const [gates, setGates] = useState<LoginGate[]>([]);
  const [ids, setIds] = useState<UserIdentity[]>([]);
  const [error, setError] = useState("");
  const [needReauth, setNeedReauth] = useState(false);
  const params = new URLSearchParams(window.location.search);
  const linked = params.get("linked") ?? "";
  const linkError = params.get("link_error") ?? "";

  const load = async (subject: string) => {
    const r = await listIdentities(subject);
    if (r.ok) setIds(r.data.identities ?? []);
  };
  useEffect(() => {
    fetch("/v1/_me", { credentials: "same-origin" })
      .then((r) => (r.ok ? r.json() : null))
      .then((p: { subject?: string; auth?: { gate?: string } } | null) => {
        if (!p?.subject) return;
        setMe({ subject: p.subject, gate: p.auth?.gate ?? "" });
        void load(p.subject);
      })
      .catch(() => {});
    fetch("/ui/login-config.json", { credentials: "same-origin" })
      .then((r) => (r.ok ? r.json() : null))
      .then((raw) => setGates(parseLoginConfig(raw).gates))
      .catch(() => {});
  }, []);

  if (!me) return null;
  const linkable = gates.filter(
    (g) => REDIRECT_GATE_KINDS.includes(g.kind) && g.name !== me.gate && !ids.some((i) => i.gate === g.name),
  );
  const current = gates.find((g) => g.name === me.gate);
  const label = (name: string) => gates.find((g) => g.name === name)?.label ?? name;

  const link = async (gate: string) => {
    setError("");
    setNeedReauth(false);
    const r = await startLink(me.subject, gate);
    if (r.ok) {
      window.location.assign(r.data.redirect);
      return;
    }
    if (r.code === "reauth_required") setNeedReauth(true);
    setError(linkErrorMessage(r.code, t));
  };
  const remove = async (gate: string) => {
    if (!confirm(t("access.account.links.confirmUnlink", { label: label(gate) }))) return;
    const r = await unlink(me.subject, gate);
    if (!r.ok) {
      if (r.code === "reauth_required") setNeedReauth(true);
      setError(r.code === "reauth_required" ? linkErrorMessage(r.code, t) : r.message);
      return;
    }
    if (gate === me.gate) {
      window.location.assign("/ui/login");
      return;
    }
    void load(me.subject);
    onChanged?.();
  };

  return (
    // The account page's pane carries the title; this is its body.
    <>
      {linked && (
        <div className="settings-flash" role="status">
          {t("access.account.links.linked", { label: label(linked) })}
        </div>
      )}
      {linkError && (
        <div className="settings-error" role="alert">
          {linkErrorMessage(linkError, t)}
        </div>
      )}
      {error && (
        <div className="settings-error" role="alert">
          {error}
        </div>
      )}
      {needReauth && current && REDIRECT_GATE_KINDS.includes(current.kind) && (
        <p>
          <a className="console-btn" href={redirectLoginHref(current.name, "/ui/account", true)}>
            {t("access.account.links.signInAgainWith", { label: current.label })}
          </a>
        </p>
      )}
      {needReauth && (!current || !REDIRECT_GATE_KINDS.includes(current.kind)) && (
        <p className="settings-muted">{t("access.account.links.signOutAndIn")}</p>
      )}
      <div className="console-section-label">{t("access.account.links.youCanSignInWith")}</div>
      {ids.length === 0 && <p className="settings-muted">{t("access.account.links.none")}</p>}
      <table className="settings-table">
        <tbody>
          {ids.map((i) => (
            <tr key={i.gate}>
              <td>{label(i.gate)}</td>
              <td className="settings-muted">{i.email || i.external_subject}</td>
              <td className="settings-row-actions">
                {i.operator_only_unlink ? (
                  <span className="settings-muted">{t("access.account.links.operatorOnly")}</span>
                ) : (
                  gates.find((g) => g.name === i.gate)?.kind !== "password" && (
                    <button type="button" className="console-btn" onClick={() => void remove(i.gate)}>
                      {t("access.account.links.unlink")}
                    </button>
                  )
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {linkable.length > 0 && (
        <>
          <div className="console-section-label">{t("access.account.links.linkAnother")}</div>
          <div className="account-actions">
            {linkable.map((g) => (
              <button key={g.name} type="button" className="console-btn" onClick={() => void link(g.name)}>
                {t("access.account.links.link", { label: g.label })}
              </button>
            ))}
          </div>
        </>
      )}
    </>
  );
}
