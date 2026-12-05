import { useState, type FormEvent } from "react";
import { authzEvaluate, authzExplain, authzSimulate, type AuthzDecision, type AuthzExplain, type AuthzSimulateResult } from "../../api";
import { catalogType, evaluationRequest, parseDraftDoc, selectorShape, typeLevelActions, type AclCatalog } from "../../lib/aclRules";
import ErrorNotice from "../ErrorNotice";
import Splitter from "../Splitter";
import { CollapseButton, DetailHeader, PaneRail, usePersistedFlag } from "../console/parts";
import { useAccessT, type AccessT } from "../../i18n/access";
import { effectLabel, kindLabel } from "./labels";

// SimulatorTab — "as <subject>, may I <action> <resource> [in this context]?"
// Saved state: the decision from /v1/_authz/evaluation and the rule trail from
// /v1/_authz/explain. Draft mode: the same question against the stored state
// plus unsaved lists and bindings via /v1/_authz/simulate — now vs with the
// draft. Nothing is written in either mode.
//
// Laid out as the two-pane console of the other Access pages: the question (and
// its context and draft) on the left, the answer on the right.

// An example draft for the draft box's placeholder: YAML, identifiers only.
const DRAFT_EXAMPLE =
  "acls:\n  - name: interns\n    rules:\n      - effect: deny\n        actions: [invoke]\n        resources: ['tool:Workspace']\nbindings:\n  - acl: interns\n    subject_kind: user\n    subject_id: alice";

function idPlaceholder(tr: AccessT, cat: AclCatalog, type: string): string {
  const t = catalogType(cat, type);
  if (!t) return "";
  const name = tr("access.acl.sim.ph.name");
  switch (selectorShape(t)) {
    case "glob":
      return tr("access.acl.sim.ph.glob", { example: type === "tool" ? "Workspace" : type === "agent" ? "chat/support" : name });
    case "enum":
      return tr("access.acl.sim.ph.enum", { list: t.scopes!.join(", ") });
    case "scoped":
      return tr("access.acl.sim.ph.scoped", { example: `${t.scopes![0]}${t.separator}${t.separator === ":" ? "/path" : name}` });
  }
}

export default function SimulatorTab({
  tenant,
  catalog,
  draft,
  onDraft,
  useDraft,
  onUseDraft,
  title,
}: {
  // The page's title line (the tenant and the mode), drawn above the panes.
  title?: React.ReactNode;
  tenant?: string;
  catalog: AclCatalog | null;
  draft: string;
  onDraft: (text: string) => void;
  useDraft: boolean;
  onUseDraft: (on: boolean) => void;
}) {
  const [subject, setSubject] = useState("");
  const [type, setType] = useState("agent");
  const [action, setAction] = useState("run");
  const [id, setId] = useState("");
  const [owner, setOwner] = useState("");
  const [transport, setTransport] = useState("");
  const [interactive, setInteractive] = useState(false);
  const [agent, setAgent] = useState("");
  const [depth, setDepth] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const [saved, setSaved] = useState<{ decision: AuthzDecision; explain: AuthzExplain } | null>(null);
  const [sim, setSim] = useState<{ result: AuthzSimulateResult; missing: string[] } | null>(null);
  const [formHidden, setFormHidden] = usePersistedFlag("loomcycle.simulator.collapsed.form");
  const tr = useAccessT();

  if (!catalog) {
    return (
      <div className="console-page">
        <div className="console-title">
          <h2>{tr("access.acl.sim.title")}</h2>
          {title}
        </div>
        <p className="settings-muted">{tr("access.acl.sim.loadingCatalog")}</p>
      </div>
    );
  }
  const verbs = catalogType(catalog, type)?.verbs ?? [];
  // A verb asked only of every instance: the server refuses a question naming
  // one, so the id is not asked for (and not sent).
  const ct = catalogType(catalog, type);
  const everyOnly = !!ct && typeLevelActions(ct, [action]).length > 0;

  const ask = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    setErr(null);
    setSaved(null);
    setSim(null);
    const req = evaluationRequest({ subject, action, type, id: everyOnly ? "" : id, owner, context: { transport, interactive, agent, depth } });
    setBusy(true);
    try {
      if (useDraft) {
        const doc = parseDraftDoc(draft, tr);
        if (!doc.ok) {
          setErr(new Error(tr("access.acl.sim.draftError", { error: doc.error })));
          return;
        }
        const r = await authzSimulate({ subject: req.subject, acls: doc.acls, bindings: doc.bindings, requests: [req] }, tenant);
        const first = (r.results ?? [])[0];
        if (first) setSim({ result: first, missing: r.missing_acls ?? [] });
      } else {
        const [decision, explain] = await Promise.all([authzEvaluate(req, tenant), authzExplain(req, tenant)]);
        setSaved({ decision, explain });
      }
    } catch (e2) {
      setErr(e2);
    } finally {
      setBusy(false);
    }
  };

  const answerTitle = sim
    ? sim.result.changed
      ? tr("access.acl.sim.changes")
      : tr("access.acl.sim.noChangeTitle")
    : saved
      ? tr("access.acl.sim.answer")
      : "";
  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{tr("access.acl.sim.title")}</h2>
        {title}
      </div>
      <Splitter
        className="console-split"
        defaultLeftWidth={420}
        minLeftWidth={320}
        minRightWidth={420}
        storageKey="loomcycle.split.simulator"
        hideLeft={formHidden}
        onHandleDoubleClick={() => setFormHidden(true)}
        leftRail={<PaneRail label={tr("access.acl.sim.question")} onExpand={() => setFormHidden(false)} />}
      >
        <div className="console-pane">
          <div className="console-toolbar">
            <span className="console-tree-count">{tr("access.acl.sim.question")}</span>
            <div className="console-toolbar-actions">
              <CollapseButton label={tr("access.acl.sim.question")} onClick={() => setFormHidden(true)} />
            </div>
          </div>
          <div className="console-detail-body acl-sim-pane">
            <form className="acl-sim-form" onSubmit={ask}>
              <div className="acl-sim-question">
                <span>{tr("access.acl.sim.as")}</span>
                <input
                  type="text"
                  aria-label={tr("access.acl.sim.subject")}
                  placeholder={tr("access.acl.sim.subjectPlaceholder")}
                  value={subject}
                  onChange={(e) => setSubject(e.target.value)}
                />
                <span>{tr("access.acl.sim.mayI")}</span>
                <select aria-label={tr("access.acl.sim.action")} value={action} onChange={(e) => setAction(e.target.value)}>
                  {verbs.map((v) => (
                    <option key={v} value={v}>
                      {v}
                    </option>
                  ))}
                </select>
                <select
                  aria-label={tr("access.acl.rule.resourceType")}
                  value={type}
                  onChange={(e) => {
                    const next = e.target.value;
                    setType(next);
                    const nv = catalogType(catalog, next)?.verbs ?? [];
                    if (!nv.includes(action)) setAction(nv[0] ?? "");
                    setId("");
                  }}
                >
                  {catalog.types.map((t) => (
                    <option key={t.type} value={t.type}>
                      {t.type}
                    </option>
                  ))}
                </select>
                <span>:</span>
                <input
                  type="text"
                  aria-label={tr("access.acl.sim.resourceId")}
                  placeholder={everyOnly ? tr("access.acl.sim.ph.every", { type, action }) : idPlaceholder(tr, catalog, type)}
                  value={everyOnly ? "" : id}
                  disabled={everyOnly}
                  onChange={(e) => setId(e.target.value)}
                />
                <span>?</span>
              </div>
              <details className="acl-sim-context">
                <summary>{tr("access.acl.sim.context")}</summary>
                <div className="acl-form-row">
                  <label className="acl-inline-label">
                    {tr("access.acl.sim.transport")}
                    <select aria-label={tr("access.acl.sim.transport")} value={transport} onChange={(e) => setTransport(e.target.value)}>
                      <option value="">{tr("access.acl.sim.thisRequest")}</option>
                      {catalog.transports.map((t) => (
                        <option key={t} value={t}>
                          {t}
                        </option>
                      ))}
                    </select>
                  </label>
                  <label className="acl-check">
                    <input type="checkbox" checked={interactive} onChange={(e) => setInteractive(e.target.checked)} /> {tr("access.acl.sim.interactiveRun")}
                  </label>
                  <input
                    type="text"
                    aria-label={tr("access.acl.sim.owner")}
                    placeholder={tr("access.acl.sim.ownerPlaceholder")}
                    value={owner}
                    onChange={(e) => setOwner(e.target.value)}
                  />
                  <input
                    type="text"
                    aria-label={tr("access.acl.sim.runAgent")}
                    placeholder={tr("access.acl.sim.runAgentPlaceholder")}
                    value={agent}
                    onChange={(e) => setAgent(e.target.value)}
                  />
                  <input
                    type="text"
                    aria-label={tr("access.acl.sim.spawnDepth")}
                    inputMode="numeric"
                    placeholder={tr("access.acl.sim.spawnDepth")}
                    value={depth}
                    onChange={(e) => setDepth(e.target.value)}
                  />
                </div>
              </details>
              <div className="acl-form-row">
                <label className="acl-check">
                  <input type="checkbox" checked={useDraft} onChange={(e) => onUseDraft(e.target.checked)} /> {tr("access.acl.sim.useDraft")}
                </label>
                <button type="submit" className="console-btn console-primary" disabled={busy || !action}>
                  {busy ? tr("access.acl.sim.asking") : tr("access.acl.sim.ask")}
                </button>
              </div>
              {useDraft && (
                <div className="acl-sim-draft">
                  <p className="settings-help">
                    {tr.rich("access.acl.sim.draftHelp", { acls: <code>{"acls"}</code>, bindings: <code>{"bindings"}</code> })}
                  </p>
                  {/* The draft is YAML, and its placeholder an example of it: identifiers, not prose. */}
                  <textarea
                    data-i18n-ignore
                    className="acl-text"
                    aria-label={tr("access.acl.sim.draft")}
                    spellCheck={false}
                    rows={12}
                    value={draft}
                    placeholder={DRAFT_EXAMPLE}
                    onChange={(e) => onDraft(e.target.value)}
                  />
                </div>
              )}
            </form>
          </div>
        </div>
        <div className="console-pane">
          <div className="console-detail">
            <DetailHeader
              crumbs={[{ label: tr("access.acl.sim.title") }, { label: answerTitle || tr("access.acl.sim.notAsked") }]}
              actions={saved ? <OutcomePill d={saved.decision} /> : sim ? <OutcomePill d={sim.result.with_draft} /> : undefined}
            />
            <div className="console-detail-body">
              <ErrorNotice error={err} />
              {saved && <SavedAnswer decision={saved.decision} explain={saved.explain} />}
              {sim && <DraftAnswer result={sim.result} missing={sim.missing} />}
              {!saved && !sim && !err && (
                <p className="settings-help">{tr("access.acl.sim.help")}</p>
              )}
            </div>
          </div>
        </div>
      </Splitter>
    </div>
  );
}

// decidingReasons is the rules that made the outcome: the denies of a deny,
// the allows of an allow. The server lists every matching rule, so a deny's
// reasons also carry the allows it overrode.
export function decidingReasons(d: AuthzDecision) {
  return (d.reasons ?? []).filter((r) => r.effect === d.outcome);
}

export function OutcomePill({ d }: { d: AuthzDecision }) {
  const tr = useAccessT();
  const cls = d.outcome === "allow" ? "status-ok" : d.outcome === "deny" ? "acl-pill-deny" : "status-warn";
  return <span className={"status-pill " + cls}>{d.outcome === "no_match"
        ? tr("access.acl.outcome.noMatch")
        : d.outcome === "allow"
          ? tr("access.acl.outcome.allow")
          : d.outcome === "deny"
            ? tr("access.acl.outcome.deny")
            : d.outcome}</span>;
}

function outcomeNote(tr: AccessT, d: AuthzDecision): string {
  if (d.outcome === "no_match") {
    return d.mode === "enforce" ? tr("access.acl.sim.note.noMatchEnforce") : tr("access.acl.sim.note.noMatch", { mode: d.mode });
  }
  if (d.tenant_floor) return tr("access.acl.sim.note.floor");
  return d.outcome === "allow" ? tr("access.acl.sim.note.allow") : tr("access.acl.sim.note.deny");
}

function Reason({ r }: { r: { acl: string; rule: number; effect: string } }) {
  const tr = useAccessT();
  return (
    <span className="acl-reason">
      {tr.rich("access.acl.sim.reason", { acl: <code>{r.acl}</code>, rule: String(r.rule), effect: effectLabel(tr, r.effect) })}
    </span>
  );
}

export function SavedAnswer({ decision, explain }: { decision: AuthzDecision; explain: AuthzExplain }) {
  const tr = useAccessT();
  const traces = explain.traces ?? [];
  const applied = explain.applied_bindings ?? [];
  const missing = explain.missing_acls ?? [];
  return (
    <div className="acl-answer">
      <div className="acl-answer-head">
        <OutcomePill d={decision} /> <span className="settings-muted">{tr("access.acl.sim.mode", { mode: decision.mode })}</span>
      </div>
      <p className="settings-help">{outcomeNote(tr, decision)}</p>
      {decidingReasons(decision).length > 0 && (
        <div>
          {tr("access.acl.sim.decidedBy")}{" "}
          {decidingReasons(decision).map((r, i) => (
            <Reason key={i} r={r} />
          ))}
        </div>
      )}
      <h4>{tr("access.acl.sim.trail")}</h4>
      {traces.length === 0 ? (
        <div className="settings-muted">{tr("access.acl.sim.noTrail")}</div>
      ) : (
        <table className="settings-table acl-table">
          <thead>
            <tr>
              <th>{tr("access.acl.sim.col.list")}</th>
              <th>{tr("access.acl.sim.col.rule")}</th>
              <th>{tr("access.acl.sim.col.effect")}</th>
              <th>{tr("access.acl.sim.col.matched")}</th>
              <th>{tr("access.acl.sim.col.why")}</th>
            </tr>
          </thead>
          <tbody>
            {traces.map((t, i) => (
              <tr key={i} className={t.matched ? "acl-trace-matched" : undefined}>
                <td>
                  <code>{t.acl}</code>
                </td>
                <td>{t.rule}</td>
                <td>{effectLabel(tr, t.effect)}</td>
                <td>{t.matched ? tr("access.acl.common.yes") : tr("access.acl.common.no")}</td>
                <td className="settings-muted">{t.why}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <div className="acl-answer-meta">
        <div>
          {tr("access.acl.sim.groups")}{" "}
          {(explain.groups ?? []).length ? (
            (explain.groups ?? []).map((g) => <code key={g}>{g} </code>)
          ) : (
            <span className="settings-muted">{tr("access.acl.common.none")}</span>
          )}
        </div>
        <div>
          {tr("access.acl.sim.applied")}{" "}
          {applied.length ? (
            applied.map((b, i) => (
              <span key={i} className="acl-reason">
                <code>{b.acl}</code> → {kindLabel(tr, b.subject_kind)}
                {b.subject_id ? ` ${b.subject_id}` : ""}
              </span>
            ))
          ) : (
            <span className="settings-muted">{tr("access.acl.common.none")}</span>
          )}
        </div>
        {missing.length > 0 && <div className="settings-error">{tr("access.acl.sim.missingFull", { lists: missing.join(", ") })}</div>}
      </div>
    </div>
  );
}

export function DraftAnswer({ result, missing }: { result: AuthzSimulateResult; missing: string[] }) {
  const tr = useAccessT();
  return (
    <div className="acl-answer">
      <div className="acl-answer-head">
        {tr.rich("access.acl.sim.compare", { now: <OutcomePill d={result.now} />, draft: <OutcomePill d={result.with_draft} /> })}{" "}
        <span className={result.changed ? "acl-changed" : "settings-muted"}>
          {result.changed ? tr("access.acl.sim.changes") : tr("access.acl.sim.noChange")}
        </span>
      </div>
      <p className="settings-help">{outcomeNote(tr, result.with_draft)}</p>
      {decidingReasons(result.with_draft).length > 0 && (
        <div>
          {tr("access.acl.sim.draftDecidedBy")}{" "}
          {decidingReasons(result.with_draft).map((r, i) => (
            <Reason key={i} r={r} />
          ))}
        </div>
      )}
      {missing.length > 0 && <div className="settings-error">{tr("access.acl.sim.missing", { lists: missing.join(", ") })}</div>}
    </div>
  );
}
