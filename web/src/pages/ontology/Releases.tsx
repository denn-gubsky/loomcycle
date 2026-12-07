import { useEffect, useState } from "react";
import ErrorNotice from "../../components/ErrorNotice";
import { forbiddenKind } from "../../lib/apiError";
import { useKnowledgeT } from "../../i18n/knowledge";
import {
  type OntologyQuestionsCompare,
  type DiffOntologyReleasesResult,
  type GetOntologyReleaseResult,
  type OntologyRelease,
  type OntologyRollbackReport,
  type OntologyRollbackStep,
  applyOntologyRollback,
  diffOntologyReleases,
  getOntologyRelease,
  listOntologyReleases,
  planOntologyRollback,
} from "../../api";
import {
  diffRows,
  diffChangeLabel,
  diffSideLabel,
  diffSummary,
  previousRelease,
  refusalText,
  releaseReasonIn,
  releaseTime,
  releasesRefused,
} from "../../lib/ontologyReleaseDiff";
import type { OntologyPlanResult } from "../../lib/ontologyRetirePlan";
import {
  rollbackMatchesText,
  rollbackPlanRows,
  rollbackRefusal,
  rollbackRiskWarning,
} from "../../lib/ontologyRollback";
import { QuestionsCompareView, QuestionsPlanView } from "./Questions";

// ReleasesError reads a refusal as one: a scope or access-control refusal the way
// every page shows it (ErrorNotice), and the releases routes' own 403 (`forbidden`,
// which ErrorNotice does not know) in the same "Not permitted" form, saying why.
function ReleasesError({ error }: { error: unknown }) {
  const t = useKnowledgeT();
  if (!forbiddenKind(error) && releasesRefused(error)) {
    const message = refusalText(error);
    return (
      <div className="acl-denied" role="alert">
        <div className="acl-denied-head">{t("knowledge.ontology.releases.notPermitted")}</div>
        <div>{t("knowledge.ontology.releases.refused")}</div>
        {message && <div className="settings-muted">{message}</div>}
      </div>
    );
  }
  return <ErrorNotice error={error} />;
}

// A rollback in the Releases tab (RFC GQ P5.7): the plan shown before anything is
// written, then what the apply did — or the refusal that stopped it.
type RollbackState =
  | { seq: number; plan: OntologyPlanResult; replanned?: boolean }
  | { seq: number; report: OntologyRollbackReport; questions?: OntologyQuestionsCompare }
  | { seq: number; refused: { code: string; message: string }; applied?: OntologyRollbackStep[] };

// RollbackPlanView is the plan of rolling back to a release: every change it makes,
// what each does to what rests on its entry, a warning when its risk is not none, and
// the confirm that applies it. The plan wrote nothing.
function RollbackPlanView({
  seq,
  plan,
  replanned,
  busy,
  onApply,
  onCancel,
}: {
  seq: number;
  plan: OntologyPlanResult;
  replanned?: boolean;
  busy: boolean;
  onApply: () => void;
  onCancel: () => void;
}) {
  const t = useKnowledgeT();
  const rows = rollbackPlanRows(plan);
  const warning = rollbackRiskWarning(plan, t);
  const s = String(seq);
  return (
    <div className="ontology-rollback" role="region" aria-label={t("knowledge.ontology.rollback.aria")}>
      <h4>{t("knowledge.ontology.rollback.title", { seq: s })}</h4>
      {replanned && (
        <p className="ontology-warn" role="status">
          {t("knowledge.ontology.rollback.replanned")}
        </p>
      )}
      <p className="settings-help">{t("knowledge.ontology.rollback.nothingWritten", { seq: s })}</p>
      {rows.length === 0 ? (
        <p className="settings-muted">{t("knowledge.ontology.rollback.nothing", { seq: s })}</p>
      ) : (
        <table className="settings-table ontology-rollback-plan">
          <thead>
            <tr>
              <th>{t("knowledge.ontology.rollback.col.change")}</th>
              <th>{t("knowledge.ontology.rollback.col.entry")}</th>
              <th>{t("knowledge.ontology.rollback.col.risk")}</th>
              <th>{t("knowledge.ontology.rollback.col.rests")}</th>
              <th>{t("knowledge.ontology.rollback.col.notes")}</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r, i) => (
              <tr key={`${r.op}-${r.name}-${i}`}>
                <td>{r.op}</td>
                <td>
                  <code>{r.name}</code> <span className="settings-muted">{r.kind}</span>
                </td>
                <td className={r.risk === "none" ? undefined : "ontology-warn"}>{r.risk}</td>
                <td>
                  {r.effects.length > 0 ? (
                    r.effects.map((e) => <div key={e}>{e}</div>)
                  ) : (
                    <span className="settings-muted">
                      {r.uncounted ? t("knowledge.ontology.rollback.notCounted") : t("knowledge.ontology.rollback.nothingRests")}
                    </span>
                  )}
                </td>
                <td>
                  {r.notes.map((n) => (
                    <div className="settings-muted" key={n}>
                      {n}
                    </div>
                  ))}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {warning && (
        <p className="ontology-warn" role="alert">
          {warning}
        </p>
      )}
      {!plan.complete && (
        <p className="ontology-warn">
          {t("knowledge.ontology.rollback.scopesSkipped", { skipped: plan.scopes_skipped ?? 0 })}
        </p>
      )}
      {(plan.new_issues ?? []).map((i) => (
        <p className="ontology-warn" key={i}>
          {t("knowledge.ontology.rollback.after", { issue: i })}
        </p>
      ))}
      {plan.questions && <QuestionsPlanView run={plan.questions} />}
      <div className="settings-row-actions">
        {rows.length > 0 && (
          <button type="button" disabled={busy} onClick={onApply}>
            {busy ? t("knowledge.ontology.rollback.applying") : t("knowledge.ontology.rollback.apply", { seq: s })}
          </button>
        )}{" "}
        <button type="button" className="ghost-btn" disabled={busy} onClick={onCancel}>
          {t("knowledge.ontology.rollback.cancel")}
        </button>
      </div>
    </div>
  );
}

// RollbackStepList names the writes a rollback made.
function RollbackStepList({ steps }: { steps: OntologyRollbackStep[] }) {
  const t = useKnowledgeT();
  if (steps.length === 0) return <p className="settings-muted">{t("knowledge.ontology.rollback.noWrite")}</p>;
  return (
    <ul className="ontology-rollback-applied">
      {steps.map((s, i) => (
        <li key={`${s.entry}-${i}`}>
          {s.op} <code>{s.name || s.entry}</code>
          {s.new_id && <span className="settings-muted">{t("knowledge.ontology.rollback.addedBack", { id: s.new_id })}</span>}
        </li>
      ))}
    </ul>
  );
}

// RollbackOutcome is what the apply did, or why it stopped.
function RollbackOutcome({ state, onClose }: { state: RollbackState; onClose: () => void }) {
  const t = useKnowledgeT();
  if ("plan" in state) return null;
  const close = (
    <button type="button" className="ghost-btn" onClick={onClose}>
      {t("knowledge.ontology.releases.close")}
    </button>
  );
  if ("refused" in state) {
    const partial = state.refused.code === "partially_applied";
    return (
      <div className="ontology-rollback" role="region" aria-label={t("knowledge.ontology.rollback.resultAria")}>
        <h4>
          {partial
            ? t("knowledge.ontology.rollback.partial", { seq: String(state.seq) })
            : t("knowledge.ontology.rollback.refused", { seq: String(state.seq) })}{" "}
          {close}
        </h4>
        <p className="settings-error">
          <code>{state.refused.code}</code>
          {state.refused.message && <> — {state.refused.message}</>}
        </p>
        {partial && (
          <>
            <p className="settings-help">{t("knowledge.ontology.rollback.partialHelp")}</p>
            <RollbackStepList steps={state.applied ?? []} />
          </>
        )}
      </div>
    );
  }
  const rep = state.report;
  const mismatch = rollbackMatchesText(rep, t);
  return (
    <div className="ontology-rollback" role="region" aria-label={t("knowledge.ontology.rollback.resultAria")}>
      <h4>
        {t("knowledge.ontology.rollback.done", { seq: String(rep.release) })} {close}
      </h4>
      <p>
        {rep.matches ? (
          <span className="settings-flash">{t("knowledge.ontology.rollback.matches")}</span>
        ) : (
          <span className="ontology-warn">{mismatch}</span>
        )}
      </p>
      <p className="settings-muted">
        {t.rich("knowledge.ontology.rollback.versions", {
          current: <code>{rep.content_version || "—"}</code>,
          release: <code>{rep.release_content_version || "—"}</code>,
        })}
      </p>
      {rep.rollback_release ? (
        <p>{t("knowledge.ontology.rollback.taken", { seq: String(rep.rollback_release) })}</p>
      ) : null}
      {(rep.rename_jobs ?? []).length > 0 && (
        <p className="settings-help">{t("knowledge.ontology.rollback.renameJob")}</p>
      )}
      <RollbackStepList steps={rep.applied ?? []} />
      {[...(rep.warnings ?? []), ...(rep.notes ?? [])].map((n) => (
        <p className="settings-muted" key={n}>
          {n}
        </p>
      ))}
      {state.questions && <QuestionsCompareView compare={state.questions} />}
    </div>
  );
}

// OntologyReleasesTab lists the copies of the ontology the runtime took on each
// confirm and each applied change, shows one as Markdown, and compares any two (or
// one with the ontology in force). An operator may roll the ontology back to one:
// planned first and shown, applied only on confirm with the plan's fingerprint.
export default function OntologyReleasesTab({
  currentVersion,
  canRollBack,
  runQuestions = false,
  onRolledBack,
}: {
  currentVersion?: string;
  canRollBack: boolean;
  // RFC GQ P7.6: the ontology declares competency questions, so a rollback's plan
  // runs them (which would stop passing) and its apply compares them before and after.
  runQuestions?: boolean;
  onRolledBack: () => void;
}) {
  const t = useKnowledgeT();
  const [releases, setReleases] = useState<OntologyRelease[] | null>(null);
  const [listErr, setListErr] = useState<unknown>(null);
  const [viewed, setViewed] = useState<GetOntologyReleaseResult | null>(null);
  const [from, setFrom] = useState<number | null>(null);
  const [to, setTo] = useState<number | "current">("current");
  const [diff, setDiff] = useState<DiffOntologyReleasesResult | null>(null);
  const [actErr, setActErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [rollback, setRollback] = useState<RollbackState | null>(null);

  useEffect(() => {
    let live = true;
    listOntologyReleases().then(
      (r) => {
        if (!live) return;
        const rs = r.releases ?? [];
        setReleases(rs);
        if (rs.length > 0) setFrom(rs[0].seq);
      },
      (e) => {
        if (live) setListErr(e);
      },
    );
    return () => {
      live = false;
    };
  }, []);

  const run = async (call: () => Promise<void>) => {
    if (busy) return;
    setBusy(true);
    try {
      await call();
      setActErr(null);
    } catch (e) {
      setActErr(e);
    } finally {
      setBusy(false);
    }
  };
  const view = (seq: number) =>
    void run(async () => {
      setViewed(await getOntologyRelease(seq));
    });
  const compare = (f: number, t: number | "current") =>
    void run(async () => {
      setFrom(f);
      setTo(t);
      setDiff(await diffOntologyReleases(f, t));
    });
  const planRollback = (seq: number) =>
    void run(async () => {
      setRollback(null);
      setRollback({ seq, plan: await planOntologyRollback(seq, runQuestions) });
    });
  // A write was made (in whole or in part): the rollback took releases and may have
  // started a rename job, so the list and the page above it are read again.
  const afterWrite = async () => {
    onRolledBack();
    try {
      setReleases((await listOntologyReleases()).releases ?? []);
    } catch {
      // the outcome is already shown; the list stays as it was
    }
  };
  const applyRollback = () =>
    void run(async () => {
      if (!rollback || !("plan" in rollback)) return;
      const { seq, plan } = rollback;
      const res = await applyOntologyRollback(seq, plan.fingerprint, runQuestions);
      if (res.ok) {
        setRollback({ seq, report: res.data.rollback, questions: res.data.questions_run });
        await afterWrite();
        return;
      }
      const refused = rollbackRefusal(res.failure);
      // The ontology moved after the plan: plan again and show it. Never applied on
      // its own — the operator confirms against the counts that hold now.
      if (refused.code === "plan_stale" || refused.code === "plan_required") {
        setRollback({ seq, plan: await planOntologyRollback(seq, runQuestions), replanned: true });
        return;
      }
      const applied = res.failure.body?.applied ?? [];
      setRollback({ seq, refused, applied });
      if (applied.length > 0) await afterWrite();
    });

  if (listErr) return <ReleasesError error={listErr} />;
  if (releases === null) return <p className="settings-muted">{t("knowledge.ontology.releases.reading")}</p>;

  const rows = diff ? diffRows(diff, t) : [];
  return (
    <>
      <p className="settings-help">
        {t.rich("knowledge.ontology.releases.help", {
          release: <strong>{t("knowledge.ontology.releases.helpRelease")}</strong>,
          catchUp: <em>{t("knowledge.ontology.releases.helpCatchUp")}</em>,
          contentVersion: <strong>{t("knowledge.ontology.releases.helpContentVersion")}</strong>,
        })}
        {canRollBack && (
          <>
            {" "}
            {t.rich("knowledge.ontology.releases.helpRollback", {
              rollBack: <strong>{t("knowledge.ontology.releases.helpRollBackTitle")}</strong>,
            })}
          </>
        )}
      </p>

      {releases.length === 0 ? (
        <p className="settings-muted">{t("knowledge.ontology.releases.none")}</p>
      ) : (
        <>
          <table className="settings-table ontology-releases">
            <thead>
              <tr>
                <th>#</th>
                <th>{t("knowledge.ontology.releases.col.taken")}</th>
                <th>{t("knowledge.ontology.releases.col.reason")}</th>
                <th>{t("knowledge.ontology.releases.col.contentVersion")}</th>
                <th>{t("knowledge.ontology.releases.col.by")}</th>
                <th>{t("knowledge.ontology.releases.col.entries")}</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {releases.map((r) => {
                const prev = previousRelease(releases, r.seq);
                return (
                  <tr key={r.seq}>
                    <td>{r.seq}</td>
                    <td>{releaseTime(r.created_at)}</td>
                    <td>{releaseReasonIn(r.reason, t)}</td>
                    <td>
                      <code>{r.content_version || "—"}</code>
                      {currentVersion && r.content_version === currentVersion && (
                        <span className="settings-flash">{t("knowledge.ontology.releases.inForce")}</span>
                      )}
                      {r.redacted && (
                        <>
                          {" "}
                          <span className="chunk-badge" title={t("knowledge.ontology.releases.redactedTitle")}>
                            {t("knowledge.ontology.releases.redacted")}
                          </span>
                        </>
                      )}
                    </td>
                    <td>{r.actor || <span className="settings-muted">—</span>}</td>
                    <td>{r.entries}</td>
                    <td className="settings-row-actions">
                      <button type="button" className="ghost-btn" disabled={busy} onClick={() => view(r.seq)}>
                        {t("knowledge.ontology.releases.view")}
                      </button>
                      {prev && (
                        <button
                          type="button"
                          className="ghost-btn"
                          disabled={busy}
                          onClick={() => compare(prev.seq, r.seq)}
                        >
                          {t("knowledge.ontology.releases.diffFrom", { seq: String(prev.seq) })}
                        </button>
                      )}
                      <button
                        type="button"
                        className="ghost-btn"
                        disabled={busy}
                        onClick={() => compare(r.seq, "current")}
                      >
                        {t("knowledge.ontology.releases.diffCurrent")}
                      </button>
                      {canRollBack && (
                        <button
                          type="button"
                          className="ghost-btn"
                          disabled={busy}
                          aria-label={t("knowledge.ontology.releases.rollBackAria", { seq: String(r.seq) })}
                          onClick={() => planRollback(r.seq)}
                        >
                          {t("knowledge.ontology.releases.rollBack")}
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>

          <div className="settings-row">
            <label>
              {t("knowledge.ontology.releases.from")}{" "}
              <select
                aria-label={t("knowledge.ontology.releases.fromAria")}
                value={from ?? ""}
                onChange={(e) => setFrom(Number(e.target.value))}
              >
                {releases.map((r) => (
                  <option key={r.seq} value={r.seq}>
                    {t("knowledge.ontology.releases.release", { seq: String(r.seq) })}
                  </option>
                ))}
              </select>
            </label>{" "}
            <label>
              {t("knowledge.ontology.releases.to")}{" "}
              <select
                aria-label={t("knowledge.ontology.releases.toAria")}
                value={String(to)}
                onChange={(e) => setTo(e.target.value === "current" ? "current" : Number(e.target.value))}
              >
                <option value="current">{t("knowledge.ontology.releases.inForceOption")}</option>
                {releases.map((r) => (
                  <option key={r.seq} value={r.seq}>
                    {t("knowledge.ontology.releases.release", { seq: String(r.seq) })}
                  </option>
                ))}
              </select>
            </label>{" "}
            <button type="button" disabled={busy || from === null} onClick={() => from !== null && compare(from, to)}>
              {t("knowledge.ontology.releases.compare")}
            </button>
          </div>
        </>
      )}

      {actErr !== null && <ReleasesError error={actErr} />}

      {rollback && "plan" in rollback && (
        <RollbackPlanView
          seq={rollback.seq}
          plan={rollback.plan}
          replanned={rollback.replanned}
          busy={busy}
          onApply={applyRollback}
          onCancel={() => setRollback(null)}
        />
      )}
      {rollback && <RollbackOutcome state={rollback} onClose={() => setRollback(null)} />}

      {diff && (
        <div className="ontology-release-diff">
          <h4>
            {t("knowledge.ontology.releases.diffTitle", {
              from: diffSideLabel(diff.from, t),
              to: diffSideLabel(diff.to, t),
              summary: diffSummary(diff, t),
            })}
          </h4>
          <p className="settings-muted">
            {t.rich("knowledge.ontology.releases.contentVersion", {
              from: <code>{diff.from.content_version || "—"}</code>,
              to: <code>{diff.to.content_version || "—"}</code>,
            })}
          </p>
          {(diff.issues ?? []).map((i) => (
            <p className="ontology-warn" key={i}>
              {i}
            </p>
          ))}
          {rows.length > 0 && (
            <table className="settings-table ontology-compare">
              <thead>
                <tr>
                  <th>{t("knowledge.ontology.releases.col.entry")}</th>
                  <th>{t("knowledge.ontology.releases.col.field")}</th>
                  <th>{t("knowledge.ontology.releases.col.before")}</th>
                  <th>{t("knowledge.ontology.releases.col.after")}</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((row) =>
                  (row.lines.length > 0 ? row.lines : [{ field: "", before: "", after: "" }]).map((l, i) => (
                    <tr key={`${row.chunkId}-${i}`} data-chunk={row.chunkId}>
                      {i === 0 && (
                        <td rowSpan={Math.max(row.lines.length, 1)}>
                          <code>{row.name}</code>{" "}
                          <span className="settings-muted">
                            {row.kind} · {diffChangeLabel(row.change, t)}
                          </span>
                        </td>
                      )}
                      <td>{l.field}</td>
                      <td className="ontology-diff-before">{l.before}</td>
                      <td className="ontology-diff-after">{l.after}</td>
                    </tr>
                  )),
                )}
              </tbody>
            </table>
          )}
        </div>
      )}

      {viewed && (
        <div className="ontology-release-view">
          <h4>
            {t("knowledge.ontology.releases.viewTitle", {
              seq: String(viewed.release.seq),
              reason: releaseReasonIn(viewed.release.reason, t),
              time: releaseTime(viewed.release.created_at),
            })}{" "}
            <button type="button" className="ghost-btn" onClick={() => setViewed(null)}>
              {t("knowledge.ontology.releases.close")}
            </button>
          </h4>
          {viewed.plan_summary && (
            <details className="settings-help">
              <summary>{t("knowledge.ontology.releases.planSummary")}</summary>
              <pre className="ontology-evidence">{JSON.stringify(viewed.plan_summary, null, 2)}</pre>
            </details>
          )}
          <pre className="ontology-evidence ontology-release-md">{viewed.export_md}</pre>
        </div>
      )}
    </>
  );
}
