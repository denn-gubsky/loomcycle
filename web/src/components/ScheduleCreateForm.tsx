import { useState } from "react";
import { scheduleDefCreate } from "../api";
import ScheduleRunPolicyFields, { applyRunPolicy } from "./ScheduleRunPolicyFields";
import { useAgentsT } from "../i18n/agents";

interface Props {
  existingNames: string[];
  onClose: () => void;
  onCreated: () => void;
}

// ScheduleCreateForm authors a brand-new schedule from scratch (no
// template). Sibling of ScheduleForkForm — fork inherits a template's
// agent/prompt and only overlays identity, whereas create supplies the
// full minimum: name + agent + cron, plus an optional prompt and the
// same identity/credentials fields. Submits via scheduleDefCreate
// (op:"create", promote on by default). The cron-XOR-user_tier_schedules
// and agent-required invariants are enforced server-side.
export default function ScheduleCreateForm({ existingNames, onClose, onCreated }: Props) {
  const t = useAgentsT();
  const [name, setName] = useState("");
  const [agent, setAgent] = useState("");
  const [cron, setCron] = useState("");
  const [prompt, setPrompt] = useState("");
  const [userID, setUserID] = useState("");
  const [userTier, setUserTier] = useState("");
  const [timezone, setTimezone] = useState("");
  const [maxFires, setMaxFires] = useState("");
  const [policy, setPolicy] = useState("");
  const [catchUpMax, setCatchUpMax] = useState("");
  const [credentialsJSON, setCredentialsJSON] = useState('{"":""}');
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) {
      setErr(t("agents.scheduleForm.nameRequired"));
      return;
    }
    if (existingNames.includes(name.trim())) {
      setErr(t("agents.scheduleForm.exists", { name: name.trim() }));
      return;
    }
    if (!agent.trim()) {
      setErr(t("agents.scheduleForm.agentRequired"));
      return;
    }
    if (!cron.trim()) {
      setErr(t("agents.scheduleForm.cronRequired"));
      return;
    }

    let credentials: Record<string, string> = {};
    if (credentialsJSON.trim()) {
      try {
        const parsed = JSON.parse(credentialsJSON);
        if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
          throw new Error(t("agents.scheduleForm.credentialsObject"));
        }
        for (const [k, v] of Object.entries(parsed)) {
          if (k && typeof v === "string") credentials[k] = v;
        }
      } catch (e) {
        setErr(t("agents.scheduleForm.credentialsError", { error: e instanceof Error ? e.message : String(e) }));
        return;
      }
    }

    const overlay: Record<string, unknown> = {
      agent: agent.trim(),
      schedule: cron.trim(),
    };
    if (prompt.trim()) {
      // Operator-authored → trusted-text (matches the run path's segment
      // shape; the scheduler replays this verbatim as the run's input).
      overlay.prompt = [
        { role: "user", content: [{ type: "trusted-text", text: prompt }] },
      ];
    }
    if (userID.trim()) overlay.user_id = userID.trim();
    if (userTier.trim()) overlay.user_tier = userTier.trim();
    if (timezone.trim()) overlay.timezone = timezone.trim();
    // max_fires: lifetime fire cap. Blank = omit (unbounded); 0 = explicit
    // unbounded; N>0 auto-retires after N fires. Omit-empty discipline so a
    // blank field never sends 0 and surprises the operator.
    if (maxFires.trim()) {
      const n = parseInt(maxFires.trim(), 10);
      if (!Number.isInteger(n) || n < 0) {
        setErr(t("agents.scheduleForm.maxFiresInvalid"));
        return;
      }
      overlay.max_fires = n;
    }
    const policyErr = applyRunPolicy(overlay, policy, catchUpMax, (max) =>
      t("agents.policy.catchUpInvalid", { max: String(max) }),
    );
    if (policyErr) {
      setErr(policyErr);
      return;
    }
    if (Object.keys(credentials).length > 0) overlay.user_credentials = credentials;

    setBusy(true);
    setErr(null);
    try {
      await scheduleDefCreate({ name: name.trim(), overlay, promote: true });
      onCreated();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <h3>{t("agents.scheduleForm.newTitle")}</h3>
          <button onClick={onClose} className="modal-close">
            ×
          </button>
        </div>
        <form onSubmit={handleSubmit} className="modal-body">
          <label className="modal-field">
            <span>{t("agents.scheduleForm.name")}</span>
            <input
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              /* i18n-allow: example schedule name (an identifier) */ placeholder="nightly-digest"
              autoFocus
            />
          </label>
          <label className="modal-field">
            <span>{t("agents.scheduleForm.agent")}</span>
            <input
              type="text"
              value={agent}
              onChange={(e) => setAgent(e.target.value)}
              placeholder={t("agents.scheduleForm.agentPlaceholder")}
            />
          </label>
          <label className="modal-field">
            <span>{t("agents.scheduleForm.cron")}</span>
            <input
              type="text"
              value={cron}
              onChange={(e) => setCron(e.target.value)}
              placeholder={t("agents.scheduleForm.cronPlaceholder")}
            />
          </label>
          <label className="modal-field">
            <span>{t("agents.scheduleForm.prompt")}</span>
            <textarea
              value={prompt}
              onChange={(e) => setPrompt(e.target.value)}
              rows={4}
              placeholder={t("agents.scheduleForm.promptPlaceholder")}
              spellCheck={false}
            />
          </label>
          <label className="modal-field">
            <span>{t("agents.scheduleForm.optional", { field: "user_id" })}</span>
            <input
              type="text"
              value={userID}
              onChange={(e) => setUserID(e.target.value)}
              /* i18n-allow: example user id */ placeholder="alice@example.com"
            />
          </label>
          <label className="modal-field">
            <span>{t("agents.scheduleForm.optional", { field: "user_tier" })}</span>
            <input
              type="text"
              value={userTier}
              onChange={(e) => setUserTier(e.target.value)}
              /* i18n-allow: user tier names (config values) */ placeholder="high | middle | low"
            />
          </label>
          <label className="modal-field">
            <span>{t("agents.scheduleForm.timezone")}</span>
            <input
              type="text"
              value={timezone}
              onChange={(e) => setTimezone(e.target.value)}
              placeholder={t("agents.scheduleForm.timezonePlaceholder")}
            />
          </label>
          <label className="modal-field">
            <span>{t("agents.scheduleForm.optional", { field: "max_fires" })}</span>
            <input
              type="number"
              min="0"
              value={maxFires}
              onChange={(e) => setMaxFires(e.target.value)}
              placeholder={t("agents.scheduleForm.maxFiresPlaceholder")}
            />
          </label>
          <ScheduleRunPolicyFields
            policy={policy}
            onPolicy={setPolicy}
            catchUpMax={catchUpMax}
            onCatchUpMax={setCatchUpMax}
          />
          <label className="modal-field">
            <span>{t("agents.scheduleForm.credentialsJsonOptional")}</span>
            <textarea
              value={credentialsJSON}
              onChange={(e) => setCredentialsJSON(e.target.value)}
              rows={3}
              /* i18n-allow: example JSON value */ placeholder='{"jobs": "<bearer>"}'
              className="modal-credentials-textarea"
              spellCheck={false}
            />
          </label>
          <div className="modal-help">{t("agents.scheduleForm.createHelp")}</div>
          {err && <div className="modal-err">{err}</div>}
          <div className="modal-actions">
            <button type="button" onClick={onClose} disabled={busy}>
              {t("agents.scheduleForm.cancel")}
            </button>
            <button type="submit" disabled={busy}>
              {busy ? t("agents.scheduleForm.creating") : t("agents.scheduleForm.create")}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
