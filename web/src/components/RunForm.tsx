import { useState } from "react";
import { type StartRunRequest } from "../api";
import { useRunsT } from "../i18n/runs";

// RunForm collects the inputs for a single run and calls onSubmit with a
// built StartRunRequest. Presentational — the caller owns the useRunStream
// and decides what to do on submit (single run, or one cell of a fan-out).
// Advanced fields are collapsed by default; allowed_hosts follows the
// trust-boundary semantics (omit = no narrowing, deny-all = []).
export default function RunForm({
  agents,
  defaultUserId,
  submitting,
  onSubmit,
  defaultAgent = "",
  defaultPrompt = "",
  onSaveDraft,
  savingDraft = false,
}: {
  agents: string[];
  defaultUserId: string;
  submitting: boolean;
  onSubmit: (req: StartRunRequest) => void;
  /**
   * Save the same request as a DRAFT instead of running it: stored, validated,
   * not started (no slot, no budget) until it is started from the runs list.
   * Omitted = no "Save as draft" button.
   */
  onSaveDraft?: (req: StartRunRequest) => void;
  savingDraft?: boolean;
  /**
   * Prefill, for a link that arrives from elsewhere in the UI with a run in mind
   * (the Ontology page's "review suggestions"). STAGED, never submitted: a link
   * that spends tokens on click is a surprise, and the operator should see the agent
   * and the prompt before anything runs.
   */
  defaultAgent?: string;
  defaultPrompt?: string;
}) {
  const t = useRunsT();
  const [agent, setAgent] = useState(defaultAgent);
  const [prompt, setPrompt] = useState(defaultPrompt);
  const [userId, setUserId] = useState(defaultUserId);
  const [userTier, setUserTier] = useState("");
  const [allowedHosts, setAllowedHosts] = useState("");
  const [denyAllHosts, setDenyAllHosts] = useState(false);
  const [webSearchFilter, setWebSearchFilter] = useState<"" | "drop" | "keep">("");
  const [metadataJSON, setMetadataJSON] = useState("");
  const [interactive, setInteractive] = useState(false);
  const [formErr, setFormErr] = useState<string | null>(null);

  // buildRequest validates the form and builds the request, or reports why it
  // cannot and returns null. One builder for both buttons, so a draft carries
  // exactly what the same run would.
  const buildRequest = (): StartRunRequest | null => {
    setFormErr(null);
    if (!agent) {
      setFormErr(t("runs.form.pickAgent"));
      return null;
    }
    if (!prompt.trim()) {
      setFormErr(t("runs.form.enterPrompt"));
      return null;
    }

    const req: StartRunRequest = { agent, prompt };
    if (userId.trim()) req.user_id = userId.trim();
    if (userTier.trim()) req.user_tier = userTier.trim();
    // allowed_hosts trust boundary: deny-all wins ([]); else a non-empty
    // list narrows; an empty box means "no narrowing" → omit the field.
    if (denyAllHosts) {
      req.allowed_hosts = [];
    } else {
      const hosts = allowedHosts
        .split(",")
        .map((h) => h.trim())
        .filter(Boolean);
      if (hosts.length > 0) req.allowed_hosts = hosts;
    }
    if (webSearchFilter) req.web_search_filter = webSearchFilter;
    if (interactive) req.interactive = true;
    if (metadataJSON.trim()) {
      try {
        const parsed = JSON.parse(metadataJSON);
        if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
          throw new Error(t("runs.form.metadataObject"));
        }
        req.metadata = parsed as Record<string, unknown>;
      } catch (e) {
        setFormErr(t("runs.form.metadataError", { error: e instanceof Error ? e.message : String(e) }));
        return null;
      }
    }
    return req;
  };

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    const req = buildRequest();
    if (req) onSubmit(req);
  };

  return (
    <form className="run-form" onSubmit={handleSubmit}>
      <div className="library-form-row">
        <label htmlFor="run-agent">{t("runs.form.agent")}</label>
        <select
          id="run-agent"
          value={agent}
          onChange={(e) => setAgent(e.target.value)}
          disabled={submitting}
        >
          <option value="">{t("runs.form.agentPlaceholder")}</option>
          {agents.map((a) => (
            <option key={a} value={a}>
              {a}
            </option>
          ))}
        </select>
      </div>

      <div className="library-form-row">
        <label htmlFor="run-prompt">{t("runs.common.prompt")}</label>
        <textarea
          id="run-prompt"
          className="library-prompt-textarea"
          value={prompt}
          onChange={(e) => setPrompt(e.target.value)}
          disabled={submitting}
          rows={6}
          placeholder={t("runs.form.promptPlaceholder")}
        />
      </div>

      <details className="run-form-advanced">
        <summary>{t("runs.form.advanced")}</summary>
        <div className="library-form-row library-form-row-quad">
          <label htmlFor="run-user-id">{"user_id"}</label>
          <input
            id="run-user-id"
            type="text"
            value={userId}
            onChange={(e) => setUserId(e.target.value)}
            disabled={submitting}
            placeholder={t("runs.common.optional")}
          />
          <label htmlFor="run-user-tier">{"user_tier"}</label>
          <input
            id="run-user-tier"
            type="text"
            value={userTier}
            onChange={(e) => setUserTier(e.target.value)}
            disabled={submitting}
            placeholder={t("runs.form.tierPlaceholder")}
          />
        </div>
        <div className="library-form-row">
          <label htmlFor="run-hosts">
            {"allowed_hosts"}
            <span className="library-modal-field-hint"> {t("runs.form.hostsHint")}</span>
          </label>
          <input
            id="run-hosts"
            type="text"
            value={allowedHosts}
            onChange={(e) => setAllowedHosts(e.target.value)}
            disabled={submitting || denyAllHosts}
            /* i18n-allow: example host names */ placeholder="api.example.com, docs.example.com"
          />
        </div>
        <div className="library-form-row library-form-row-checkbox">
          <label>
            <input
              type="checkbox"
              checked={denyAllHosts}
              onChange={(e) => setDenyAllHosts(e.target.checked)}
              disabled={submitting}
            />{" "}
            {t("runs.form.denyAllHosts")}
          </label>
        </div>
        <div className="library-form-row">
          <label htmlFor="run-wsf">{"web_search_filter"}</label>
          <select
            id="run-wsf"
            value={webSearchFilter}
            onChange={(e) =>
              setWebSearchFilter(e.target.value as "" | "drop" | "keep")
            }
            disabled={submitting}
          >
            <option value="">{t("runs.form.wsf.default")}</option>
            <option value="drop">{t("runs.form.wsf.drop")}</option>
            <option value="keep">{t("runs.form.wsf.keep")}</option>
          </select>
        </div>
        <div className="library-form-row">
          <label htmlFor="run-metadata">{t("runs.form.metadata")}</label>
          <textarea
            id="run-metadata"
            className="library-prompt-textarea mono"
            value={metadataJSON}
            onChange={(e) => setMetadataJSON(e.target.value)}
            disabled={submitting}
            rows={3}
            spellCheck={false}
            /* i18n-allow: example JSON value */ placeholder='{"repo": "acme/widgets"}'
          />
        </div>
      </details>

      <div className="library-form-row library-form-row-checkbox">
        <label>
          <input
            type="checkbox"
            checked={interactive}
            onChange={(e) => setInteractive(e.target.checked)}
            disabled={submitting}
          />{" "}
          {t("runs.form.interactive")}
        </label>
      </div>

      {formErr && <div className="modal-err">{formErr}</div>}

      <div className="run-form-actions">
        <button type="submit" className="console-btn console-primary" disabled={submitting || savingDraft}>
          {submitting ? t("runs.form.running") : t("runs.form.run")}
        </button>
        {onSaveDraft && (
          <button
            type="button"
            className="console-btn"
            disabled={submitting || savingDraft}
            title={t("runs.form.saveDraft.title")}
            onClick={() => {
              const req = buildRequest();
              if (req) onSaveDraft(req);
            }}
          >
            {savingDraft ? t("runs.common.saving") : t("runs.form.saveDraft")}
          </button>
        )}
      </div>
    </form>
  );
}
