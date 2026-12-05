import { useCallback, useEffect, useState } from "react";
import { KeyRound } from "lucide-react";
import { listUserTokens, mintUserToken, revokeUserToken, type MintedUserToken, type UserTokenMeta } from "../../api";
import { useFormat } from "@loomcycle/i18n";
import { useAccessT } from "../../i18n/access";
import { tokenStatusLabel } from "./model";

// UserTokensPanel lists a user's member tokens and mints / revokes them. A
// minted token's plaintext is shown ONCE in the reveal box.
export function UserTokensPanel({ subject, disabled }: { subject: string; disabled: boolean }) {
  const [tokens, setTokens] = useState<UserTokenMeta[] | null>(null);
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  const [minted, setMinted] = useState<MintedUserToken | null>(null);
  const [copied, setCopied] = useState(false);
  const t = useAccessT();
  const fmt = useFormat();

  const refresh = useCallback(async () => {
    setErr("");
    try {
      const resp = await listUserTokens(subject);
      setTokens(resp.tokens ?? []);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  }, [subject]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const doMint = async () => {
    setBusy(true);
    setErr("");
    try {
      const res = await mintUserToken(subject);
      setMinted(res);
      setCopied(false);
      await refresh();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const doRevoke = async (defID: string) => {
    if (!confirm(t("access.users.tokens.confirmRevoke"))) return;
    setBusy(true);
    setErr("");
    try {
      await revokeUserToken(subject, defID);
      await refresh();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const copyToken = async () => {
    if (!minted) return;
    try {
      await navigator.clipboard.writeText(minted.token);
      setCopied(true);
    } catch {
      // Clipboard may be unavailable (insecure context) — the token stays
      // visible for manual copy.
    }
  };

  return (
    <div className="users-tokens">
      <div className="users-tokens-head">
        <div className="console-section-label">{t("access.users.tokens.label")}</div>
        <button type="button" className="console-btn" onClick={() => void doMint()} disabled={busy || disabled}>
          <KeyRound size={14} /> {busy ? t("access.users.tokens.minting") : t("access.users.tokens.mint")}
        </button>
      </div>
      {disabled && (
        <div className="settings-muted">{t("access.users.tokens.disabled")}</div>
      )}
      {err && <div className="settings-error">{err}</div>}

      {minted && (
        <div className="token-reveal">
          <div className="token-reveal-head">
            <strong>{t("access.users.tokens.newFor", { name: minted.name })}</strong>
            <span className="token-reveal-warn">{minted.warning}</span>
          </div>
          <div className="token-reveal-row">
            <code className="token-secret">{minted.token}</code>
            <button type="button" onClick={() => void copyToken()} className="console-btn console-primary">
              {copied ? t("access.users.tokens.copied") : t("access.users.tokens.copy")}
            </button>
            <button type="button" onClick={() => setMinted(null)} className="console-btn">
              {t("access.users.tokens.dismiss")}
            </button>
          </div>
          <div className="token-reveal-meta">
            {t("access.users.tokens.scopes")} <code>{minted.scopes.join(", ")}</code>
          </div>
        </div>
      )}

      {tokens && tokens.length > 0 && (
        <table className="settings-table users-tokens-table">
          <thead>
            <tr>
              <th>{"def_id"}</th>
              <th>{t("access.users.tokens.col.scopes")}</th>
              <th>{t("access.users.tokens.col.created")}</th>
              <th>{t("access.users.tokens.col.status")}</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {tokens.map((tok) => (
              <tr key={tok.def_id}>
                <td>
                  <code>{tok.def_id}</code>
                </td>
                <td className="settings-muted">{tok.scopes.join(", ")}</td>
                <td className="settings-muted">{fmt.dateTime(tok.created_at)}</td>
                <td>
                  <span
                    className={"status-pill " + (tok.active ? "status-ok" : "status-retired")}
                    title={tok.expires_at ? t("access.users.tokens.expires", { when: fmt.dateTime(tok.expires_at) }) : undefined}
                  >
                    {tokenStatusLabel(tok, t)}
                  </span>
                </td>
                <td className="settings-row-actions">
                  <button
                    type="button"
                    className="ghost-btn danger"
                    onClick={() => void doRevoke(tok.def_id)}
                    disabled={busy || !tok.active}
                  >
                    {t("access.users.tokens.revoke")}
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {tokens && tokens.length === 0 && (
        <div className="settings-muted">{t("access.users.tokens.none")}</div>
      )}
    </div>
  );
}
