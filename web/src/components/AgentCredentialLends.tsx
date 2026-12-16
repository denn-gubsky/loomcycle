import { FormEvent, useState } from "react";
import { CredentialMeta, listAgentPlacements, setAgentCredentialLendTo } from "../api";
import { useAccessT } from "../i18n/access";

// AgentCredentialLends lets an operator see the credentials it placed for an
// agent and change which child agents each is lent to (RFC IK), without the
// value. The server allows the change only to the credential's placer.
export function AgentCredentialLends() {
  const t = useAccessT();
  const [agent, setAgent] = useState("");
  const [loadedFor, setLoadedFor] = useState<string | null>(null);
  const [rows, setRows] = useState<CredentialMeta[]>([]);
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const [err, setErr] = useState<string | null>(null);
  const [flash, setFlash] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const load = async (e: FormEvent) => {
    e.preventDefault();
    const name = agent.trim();
    if (!name || busy) return;
    setBusy(true);
    setErr(null);
    setFlash(null);
    try {
      const resp = await listAgentPlacements(name);
      const creds = resp.credentials ?? [];
      setRows(creds);
      setDrafts(Object.fromEntries(creds.map((c) => [c.name, (c.lend_to ?? []).join(", ")])));
      setLoadedFor(name);
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    } finally {
      setBusy(false);
    }
  };

  const save = async (name: string) => {
    if (!loadedFor || busy) return;
    setBusy(true);
    setErr(null);
    setFlash(null);
    const lendTo = (drafts[name] ?? "")
      .split(/[\s,]+/)
      .map((s) => s.trim())
      .filter(Boolean);
    try {
      const meta = await setAgentCredentialLendTo({ agent: loadedFor, name, lend_to: lendTo });
      setRows((prev) => prev.map((r) => (r.name === name ? { ...r, lend_to: meta.lend_to } : r)));
      setFlash(t("access.credentials.lends.saved", { name }));
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="cred-lends" aria-label={t("access.credentials.lends.title")}>
      <div className="console-section-label">{t("access.credentials.lends.title")}</div>
      <p className="settings-muted">{t("access.credentials.lends.about")}</p>
      <form className="users-form cred-form" onSubmit={load}>
        <label>
          <span>{t("access.credentials.lends.agent")}</span>
          <input
            type="text"
            value={agent}
            onChange={(e) => setAgent(e.target.value)}
            /* i18n-allow: example agent name */ placeholder="x/orchestrator"
            autoComplete="off"
            spellCheck={false}
          />
        </label>
        <button type="submit" disabled={busy || !agent.trim()}>
          {t("access.credentials.lends.load")}
        </button>
      </form>
      {err && <div className="settings-error">{err}</div>}
      {flash && <div className="settings-flash">{flash}</div>}
      {loadedFor && rows.length === 0 && <p className="settings-muted">{t("access.credentials.lends.none", { agent: loadedFor })}</p>}
      {rows.length > 0 && (
        <table className="console-table">
          <thead>
            <tr>
              <th>{t("access.credentials.field.name")}</th>
              <th>{t("access.credentials.lends.lendTo")}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.name}>
                <td>
                  <code>{r.name}</code>
                </td>
                <td>
                  <input
                    type="text"
                    aria-label={t("access.credentials.lends.lendToFor", { name: r.name })}
                    value={drafts[r.name] ?? ""}
                    onChange={(e) => setDrafts((d) => ({ ...d, [r.name]: e.target.value }))}
                    placeholder={t("access.credentials.lends.nobody")}
                    autoComplete="off"
                    spellCheck={false}
                  />
                </td>
                <td>
                  <button type="button" disabled={busy} onClick={() => void save(r.name)}>
                    {t("access.credentials.lends.save")}
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}
