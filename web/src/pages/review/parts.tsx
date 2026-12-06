import type {
  JudgeAgreementResponse,
  ReviewFilter,
  ReviewScope,
  RuleStatementsResponse,
  RulingRecord,
} from "../../api";
import { chunkCount, type ConfirmReason, type RulingProgress, type RulingSelection } from "@loomcycle/explorer";
import { useFormat } from "@loomcycle/i18n";
import { ApiError } from "../../lib/apiError";
import { canUndo, percent, rulingSelection } from "../../lib/review";
import { useKnowledgeT } from "../../i18n/knowledge";

// The Review page's parts that do not depend on the layout: the refusal, the ruling
// dialog and its dry-run confirm, the undo toast, the judge's agreement report and
// the list of earlier rulings. Moved out of ReviewView unchanged.

const QUOTE_CLIP = 160;
// How many of the dry run's sample of 20 the confirm lists.
const CONFIRM_SAMPLE = 6;

// noReviewRights says whether a refusal means "you may not review here": the
// review routes refuse with 403 (forbidden, or a scope or access-control
// refusal before them).
export function noReviewRights(e: unknown): boolean {
  return e instanceof ApiError && e.status === 403;
}

export function errText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

export function clip(s: string, max = QUOTE_CLIP): string {
  return s.length > max ? s.slice(0, max - 1) + "…" : s;
}

export function docHref(documentId: string | undefined, scope: ReviewScope): string | undefined {
  return documentId ? `/documents/${encodeURIComponent(documentId)}?scope=${scope}` : undefined;
}

export function ReviewNoRights({ message }: { message?: string }) {
  const t = useKnowledgeT();
  return (
    <div className="review-no-rights" role="alert">
      <div className="review-no-rights-head">{t("knowledge.review.noRights.head")}</div>
      <p>{t.rich("knowledge.review.noRights.body", { review: <code>{/* i18n-allow: ACL action name */}review</code> })}</p>
      {message && <p className="settings-muted">{message.replace(/^\d{3} [^:]*: /, "")}</p>}
    </div>
  );
}

const CONFIRM_WHY = {
  first: undefined,
  queue_changed: "knowledge.review.confirm.queueChanged",
  grew: "knowledge.review.confirm.grew",
} as const satisfies Record<ConfirmReason, string | undefined>;

export interface RuleConfirmProps {
  action: "accept" | "reject";
  dry: RuleStatementsResponse;
  why: ConfirmReason;
}

// RuleConfirm is the dry run as the reviewer sees it before anything is ruled:
// how many match, what they are, and what will be skipped.
export function RuleConfirm({ action, dry, why }: RuleConfirmProps) {
  const t = useKnowledgeT();
  const chunks = chunkCount(dry.matched);
  const sample = dry.sample ?? [];
  const whyKey = CONFIRM_WHY[why];
  return (
    <div className="review-confirm">
      {whyKey && <p className="review-warn">{t(whyKey)}</p>}
      <p>
        <strong>
          {t(action === "accept" ? "knowledge.review.confirm.accept" : "knowledge.review.confirm.reject", {
            count: dry.matched,
          })}
        </strong>
        {chunks > 1 && <> {t("knowledge.review.confirm.inRulings", { count: chunks, max: 1000 })}</>}.
      </p>
      {dry.skipped > 0 && (
        <p className="settings-muted">
          {t("knowledge.review.confirm.skipped", { skipped: dry.skipped, selected: dry.selected })}
        </p>
      )}
      {(dry.breakdown ?? []).length > 0 && (
        <ul className="review-breakdown">
          {(dry.breakdown ?? []).map((b) => (
            <li key={`${b.kind}\u0000${b.method}`}>
              {t.rich("knowledge.review.confirm.breakdown", { kind: <code>{b.kind}</code>, method: b.method, count: b.count })}
            </li>
          ))}
        </ul>
      )}
      {sample.length > 0 && (
        <>
          <div className="settings-muted">{t("knowledge.review.confirm.sample")}</div>
          <ul className="review-sample">
            {sample.slice(0, CONFIRM_SAMPLE).map((s) => (
              <li key={s.id}>
                {s.from_title || s.from_id} <code>{s.kind}</code> {s.to_title || s.to_id}
                {s.evidence?.[0] && (
                  <span className="settings-muted-inline">
                    {" "}
                    “{clip(s.evidence[0].quote, 80)}”
                    {s.evidence[0].part === "title" && ` ${t("knowledge.review.quote.title")}`}
                  </span>
                )}
              </li>
            ))}
            {sample.length > CONFIRM_SAMPLE && (
              <li className="settings-muted-inline">
                {t("knowledge.review.confirm.moreInSample", { count: sample.length - CONFIRM_SAMPLE })}
              </li>
            )}
          </ul>
        </>
      )}
    </div>
  );
}

export interface ToastState {
  text: string;
  rulingIds: string[];
  scope: ReviewScope;
  scopeId?: string;
  undoing?: boolean;
  undone?: boolean;
}

// UndoToast reports a ruling and offers to undo it; after an undo it reports
// what came back and what had changed since.
export function UndoToast({ toast, onUndo, onClose }: { toast: ToastState; onUndo?: () => void; onClose?: () => void }) {
  const t = useKnowledgeT();
  return (
    <div className="review-toast" role="status">
      <span>{toast.text}</span>
      {toast.rulingIds.length > 0 && !toast.undone && (
        <button type="button" disabled={toast.undoing} onClick={onUndo}>
          {t(toast.undoing ? "knowledge.review.toast.undoing" : "knowledge.review.toast.undo")}
        </button>
      )}
      <button type="button" className="review-toast-close" aria-label={t("knowledge.review.toast.dismiss")} onClick={onClose}>
        ×
      </button>
    </div>
  );
}

// ---- the ruling dialog ---------------------------------------------------------

export interface RuleTarget {
  label: string;
  selection: Omit<RulingSelection<ReviewFilter>, "action" | "reason">;
  // Ask the reviewer to confirm the dry run (every bulk action). A row ruled
  // from the keyboard skips it.
  confirm: boolean;
}

export interface DialogState {
  action: "accept" | "reject";
  target: RuleTarget;
  step: "reason" | "counting" | "confirm" | "ruling";
  reason: string;
  dry?: RuleStatementsResponse;
  why?: ConfirmReason;
  progress?: RulingProgress;
  error?: unknown;
}

export function RuleDialog({
  state,
  onReason,
  onStart,
  onConfirm,
  onCancel,
}: {
  state: DialogState;
  onReason: (r: string) => void;
  onStart: () => void;
  onConfirm: (ok: boolean) => void;
  onCancel: () => void;
}) {
  const t = useKnowledgeT();
  const reject = state.action === "reject";
  const canStart = !reject || state.reason.trim() !== "";
  return (
    <div className="modal-overlay" onClick={state.step === "ruling" ? undefined : onCancel}>
      <div className="modal review-modal" onClick={(e) => e.stopPropagation()}>
        <h3>
          {t(reject ? "knowledge.review.dialog.rejectTarget" : "knowledge.review.dialog.acceptTarget", {
            target: state.target.label,
          })}
        </h3>
        {state.step === "reason" && (
          <form
            onSubmit={(e) => {
              e.preventDefault();
              if (canStart) onStart();
            }}
          >
            <label className="modal-field">
              <span>{t(reject ? "knowledge.review.dialog.reasonRequired" : "knowledge.review.dialog.reasonOptional")}</span>
              <input
                autoFocus
                value={state.reason}
                placeholder={reject ? t("knowledge.review.dialog.reasonPlaceholder") : ""}
                onChange={(e) => onReason(e.target.value)}
              />
            </label>
            {state.error !== undefined && <RuleError error={state.error} />}
            <div className="modal-buttons">
              <button type="button" onClick={onCancel}>
                {t("knowledge.review.dialog.cancel")}
              </button>
              <button type="submit" className={reject ? "danger" : "primary"} disabled={!canStart}>
                {t(
                  state.target.confirm
                    ? "knowledge.review.dialog.count"
                    : reject
                      ? "knowledge.review.dialog.reject"
                      : "knowledge.review.dialog.accept",
                )}
              </button>
            </div>
          </form>
        )}
        {state.step === "counting" && <p className="settings-muted">{t("knowledge.review.dialog.counting")}</p>}
        {state.step === "confirm" && state.dry && state.why && (
          <>
            <RuleConfirm action={state.action} dry={state.dry} why={state.why} />
            <div className="modal-buttons">
              <button type="button" onClick={() => onConfirm(false)}>
                {t("knowledge.review.dialog.cancel")}
              </button>
              <button type="button" className={reject ? "danger" : "primary"} autoFocus onClick={() => onConfirm(true)}>
                {t(reject ? "knowledge.review.dialog.rejectCount" : "knowledge.review.dialog.acceptCount", {
                  count: state.dry.matched,
                })}
              </button>
            </div>
          </>
        )}
        {state.step === "ruling" && (
          <p className="settings-muted">
            {state.progress
              ? t("knowledge.review.dialog.progress", { ruled: state.progress.ruled, total: state.progress.total })
              : t("knowledge.review.dialog.ruling")}
          </p>
        )}
      </div>
    </div>
  );
}

function RuleError({ error }: { error: unknown }) {
  if (noReviewRights(error)) return <ReviewNoRights message={errText(error)} />;
  return <div className="settings-error">{errText(error)}</div>;
}

// JudgeAgreement is the judge's agreement report: per kind, the judge's
// acceptances, the sample marked for audit, and how often people agreed. Only
// the sample counts toward the rate; an acceptance someone settled unprompted
// was picked because they doubted it.
export function JudgeAgreement({ report, onAudit }: { report: JudgeAgreementResponse; onAudit?: () => void }) {
  const t = useKnowledgeT();
  const fmt = useFormat();
  return (
    <section className="review-agreement">
      <h3>{t("knowledge.review.agreement.title")}</h3>
      {report.total.accepted === 0 ? (
        <p className="settings-muted">{t("knowledge.review.agreement.none")}</p>
      ) : (
        <>
          <p className="settings-help">
            {t("knowledge.review.agreement.help")}
            {report.total.pending > 0 && onAudit && (
              <>
                {" "}
                <button type="button" onClick={onAudit}>
                  {t("knowledge.review.agreement.auditPending", { count: report.total.pending })}
                </button>
              </>
            )}
          </p>
          <table className="settings-table">
            <thead>
              <tr>
                <th>{t("knowledge.review.agreement.col.kind")}</th>
                <th>{t("knowledge.review.agreement.col.accepted")}</th>
                <th>{t("knowledge.review.agreement.col.sampled")}</th>
                <th>{t("knowledge.review.agreement.col.pending")}</th>
                <th>{t("knowledge.review.agreement.col.confirmed")}</th>
                <th>{t("knowledge.review.agreement.col.overturned")}</th>
                <th>{t("knowledge.review.agreement.col.agreement")}</th>
              </tr>
            </thead>
            <tbody>
              {[...report.kinds, report.total].map((c) => (
                <tr key={c.kind || "(total)"} className={c === report.total ? "review-agreement-total" : undefined}>
                  <td>{c === report.total ? <strong>{t("knowledge.review.agreement.allKinds")}</strong> : <code>{c.kind}</code>}</td>
                  <td>{fmt.number(c.accepted)}</td>
                  <td>{fmt.number(c.sampled)}</td>
                  <td>{fmt.number(c.pending)}</td>
                  <td>{fmt.number(c.confirmed)}</td>
                  <td>{fmt.number(c.overturned)}</td>
                  <td>{percent(c.agreement, (f) => fmt.percent(f, 0), t("knowledge.review.agreement.noRate"))}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      )}
    </section>
  );
}

// formatNs renders a unix-nanosecond time. Nanoseconds overflow a JS number's
// exact range, but a millisecond display does not need them.
export function formatNs(ns: number | undefined): string {
  if (!ns) return "";
  return new Date(ns / 1e6).toISOString().replace("T", " ").slice(0, 19);
}

// RecentRulings is the scope's earlier bulk rulings and their reverts, newest
// first, each accept or reject with its own Undo until it has been undone.
export function RecentRulings({
  rulings,
  error,
  undoingId,
  onUndo,
  onMore,
}: {
  rulings: RulingRecord[];
  error?: string;
  undoingId?: string;
  onUndo?: (r: RulingRecord) => void;
  onMore?: () => void;
}) {
  const t = useKnowledgeT();
  const fmt = useFormat();
  return (
    <section className="review-rulings">
      <h3 className="settings-subhead">{t("knowledge.review.rulings.title")}</h3>
      {error && <div className="settings-error">{error}</div>}
      {rulings.length === 0 ? (
        <p className="settings-muted">{t("knowledge.review.rulings.none")}</p>
      ) : (
        <table className="settings-table">
          <thead>
            <tr>
              <th>{t("knowledge.review.rulings.col.when")}</th>
              <th>{t("knowledge.review.rulings.col.ruling")}</th>
              <th>{t("knowledge.review.rulings.col.by")}</th>
              <th>{t("knowledge.review.rulings.col.selected")}</th>
              <th>{t("knowledge.review.rulings.col.ruled")}</th>
              <th>{t("knowledge.review.rulings.col.reason")}</th>
              <th aria-label={t("knowledge.review.rulings.col.undo")} />
            </tr>
          </thead>
          <tbody>
            {rulings.map((r) => (
              <tr key={r.id} className={`review-ruling ${r.action}${r.reverted ? " reverted" : ""}`} data-ruling={r.id}>
                <td className="settings-muted-inline">{formatNs(r.created_at)}</td>
                <td>
                  <code>{r.action}</code>
                </td>
                <td>{r.actor || r.ruled_by}</td>
                <td className="review-method">{rulingSelection(r, t)}</td>
                <td>
                  {fmt.number(r.ruled)}
                  {r.failed > 0 && (
                    <span className="settings-muted-inline">
                      {" "}
                      {t(r.action === "revert" ? "knowledge.review.rulings.changed" : "knowledge.review.rulings.failed", {
                        count: r.failed,
                      })}
                    </span>
                  )}
                </td>
                <td>{r.reason || ""}</td>
                <td>
                  {r.reverted ? (
                    <span className="settings-muted-inline" title={r.reverted_by ? t("knowledge.review.rulings.revertTitle", { id: r.reverted_by }) : undefined}
                    >
                      {t("knowledge.review.rulings.undone", { when: formatNs(r.reverted_at) })}
                    </span>
                  ) : canUndo(r) ? (
                    <button type="button" disabled={undoingId !== undefined} onClick={() => onUndo?.(r)}>
                      {t(undoingId === r.id ? "knowledge.review.toast.undoing" : "knowledge.review.toast.undo")}
                    </button>
                  ) : null}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {onMore && (
        <button type="button" onClick={onMore}>
          {t("knowledge.review.rulings.more")}
        </button>
      )}
    </section>
  );
}
