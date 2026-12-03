import { useCallback, useEffect, useState } from "react";
import { KeyRound } from "lucide-react";
import { listUserTokens, mintUserToken, revokeUserToken, type MintedUserToken, type UserTokenMeta } from "../../api";
import { tokenStatusLabel } from "./model";

// UserTokensPanel lists a user's member tokens and mints / revokes them. A
// minted token's plaintext is shown ONCE in the reveal box.
export function UserTokensPanel({ subject, disabled }: { subject: string; disabled: boolean }) {
  const [tokens, setTokens] = useState<UserTokenMeta[] | null>(null);
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);
  const [minted, setMinted] = useState<MintedUserToken | null>(null);
  const [copied, setCopied] = useState(false);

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
    if (!confirm("Revoke this token? It stops authenticating immediately and cannot be undone.")) return;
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
        <div className="console-section-label">tokens</div>
        <button type="button" className="console-btn" onClick={() => void doMint()} disabled={busy || disabled}>
          <KeyRound size={14} /> {busy ? "minting…" : "Mint token"}
        </button>
      </div>
      {disabled && (
        <div className="settings-muted">this user is disabled — re-enable it to mint new tokens.</div>
      )}
      {err && <div className="settings-error">{err}</div>}

      {minted && (
        <div className="token-reveal">
          <div className="token-reveal-head">
            <strong>New token for “{minted.name}”</strong>
            <span className="token-reveal-warn">{minted.warning}</span>
          </div>
          <div className="token-reveal-row">
            <code className="token-secret">{minted.token}</code>
            <button type="button" onClick={() => void copyToken()} className="console-btn console-primary">
              {copied ? "copied ✓" : "copy"}
            </button>
            <button type="button" onClick={() => setMinted(null)} className="console-btn">
              dismiss
            </button>
          </div>
          <div className="token-reveal-meta">
            scopes <code>{minted.scopes.join(", ")}</code>
          </div>
        </div>
      )}

      {tokens && tokens.length > 0 && (
        <table className="settings-table users-tokens-table">
          <thead>
            <tr>
              <th>def_id</th>
              <th>scopes</th>
              <th>created</th>
              <th>status</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {tokens.map((t) => (
              <tr key={t.def_id}>
                <td>
                  <code>{t.def_id}</code>
                </td>
                <td className="settings-muted">{t.scopes.join(", ")}</td>
                <td className="settings-muted">{new Date(t.created_at).toLocaleString()}</td>
                <td>
                  <span
                    className={"status-pill " + (t.active ? "status-ok" : "status-retired")}
                    title={t.expires_at ? "expires " + new Date(t.expires_at).toLocaleString() : undefined}
                  >
                    {tokenStatusLabel(t)}
                  </span>
                </td>
                <td className="settings-row-actions">
                  <button
                    type="button"
                    className="ghost-btn danger"
                    onClick={() => void doRevoke(t.def_id)}
                    disabled={busy || !t.active}
                  >
                    revoke
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {tokens && tokens.length === 0 && (
        <div className="settings-muted">no tokens minted for this user yet.</div>
      )}
    </div>
  );
}
