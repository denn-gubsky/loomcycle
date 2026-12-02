import type {
  JudgeAgreementResponse,
  ReviewFilter,
  ReviewScope,
  RuleStatementsResponse,
  RulingRecord,
} from "../../api";
import { chunkCount, type ConfirmReason, type RulingProgress, type RulingSelection } from "@loomcycle/explorer";
import { ApiError } from "../../lib/apiError";
import { canUndo, percent, rulingSelection } from "../../lib/review";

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
  return (
    <div className="review-no-rights" role="alert">
      <div className="review-no-rights-head">No review rights here</div>
      <p>
        Reviewing proposed statements is for an admin, a tenant operator, or a member holding the
        access-control action <code>review</code> on the documents&rsquo; paths. Ask an operator for a{" "}
        <code>review</code> grant on the paths you should review.
      </p>
      {message && <p className="settings-muted">{message.replace(/^\d{3} [^:]*: /, "")}</p>}
    </div>
  );
}

const CONFIRM_WHY: Record<ConfirmReason, string | undefined> = {
  first: undefined,
  queue_changed: "The queue changed since the last count, so it was counted again.",
  grew: "More proposals matched while this ruling ran than you confirmed. Confirm the new count to go on.",
};

export interface RuleConfirmProps {
  action: "accept" | "reject";
  dry: RuleStatementsResponse;
  why: ConfirmReason;
}

// RuleConfirm is the dry run as the reviewer sees it before anything is ruled:
// how many match, what they are, and what will be skipped.
export function RuleConfirm({ action, dry, why }: RuleConfirmProps) {
  const verb = action === "accept" ? "Accept" : "Reject";
  const chunks = chunkCount(dry.matched);
  const sample = dry.sample ?? [];
  return (
    <div className="review-confirm">
      {CONFIRM_WHY[why] && <p className="review-warn">{CONFIRM_WHY[why]}</p>}
      <p>
        <strong>
          {verb} {dry.matched.toLocaleString("en-US")} statement{dry.matched === 1 ? "" : "s"}
        </strong>
        {chunks > 1 && <> in {chunks} rulings of up to 1,000 each</>}.
      </p>
      {dry.skipped > 0 && (
        <p className="settings-muted">
          {dry.skipped.toLocaleString("en-US")} of the first {dry.selected.toLocaleString("en-US")} are not
          yours to rule and will be skipped.
        </p>
      )}
      {(dry.breakdown ?? []).length > 0 && (
        <ul className="review-breakdown">
          {(dry.breakdown ?? []).map((b) => (
            <li key={`${b.kind}\u0000${b.method}`}>
              <code>{b.kind}</code> by {b.method}: {b.count.toLocaleString("en-US")}
            </li>
          ))}
        </ul>
      )}
      {sample.length > 0 && (
        <>
          <div className="settings-muted">Sample</div>
          <ul className="review-sample">
            {sample.slice(0, CONFIRM_SAMPLE).map((s) => (
              <li key={s.id}>
                {s.from_title || s.from_id} <code>{s.kind}</code> {s.to_title || s.to_id}
                {s.evidence?.[0] && (
                  <span className="settings-muted-inline">
                    {" "}
                    &ldquo;{clip(s.evidence[0].quote, 80)}&rdquo;{s.evidence[0].part === "title" && " (title)"}
                  </span>
                )}
              </li>
            ))}
            {sample.length > CONFIRM_SAMPLE && (
              <li className="settings-muted-inline">+{sample.length - CONFIRM_SAMPLE} more in the sample</li>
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
  return (
    <div className="review-toast" role="status">
      <span>{toast.text}</span>
      {toast.rulingIds.length > 0 && !toast.undone && (
        <button type="button" disabled={toast.undoing} onClick={onUndo}>
          {toast.undoing ? "Undoing…" : "Undo"}
        </button>
      )}
      <button type="button" className="review-toast-close" aria-label="dismiss" onClick={onClose}>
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
  const reject = state.action === "reject";
  const canStart = !reject || state.reason.trim() !== "";
  return (
    <div className="modal-overlay" onClick={state.step === "ruling" ? undefined : onCancel}>
      <div className="modal review-modal" onClick={(e) => e.stopPropagation()}>
        <h3>
          {reject ? "Reject" : "Accept"} {state.target.label}
        </h3>
        {state.step === "reason" && (
          <form
            onSubmit={(e) => {
              e.preventDefault();
              if (canStart) onStart();
            }}
          >
            <label className="modal-field">
              <span>{reject ? "Reason (required)" : "Reason (optional)"}</span>
              <input
                autoFocus
                value={state.reason}
                placeholder={reject ? "why are these wrong?" : ""}
                onChange={(e) => onReason(e.target.value)}
              />
            </label>
            {state.error !== undefined && <RuleError error={state.error} />}
            <div className="modal-buttons">
              <button type="button" onClick={onCancel}>
                Cancel
              </button>
              <button type="submit" className={reject ? "danger" : "primary"} disabled={!canStart}>
                {state.target.confirm ? "Count" : reject ? "Reject" : "Accept"}
              </button>
            </div>
          </form>
        )}
        {state.step === "counting" && <p className="settings-muted">Counting what matches…</p>}
        {state.step === "confirm" && state.dry && state.why && (
          <>
            <RuleConfirm action={state.action} dry={state.dry} why={state.why} />
            <div className="modal-buttons">
              <button type="button" onClick={() => onConfirm(false)}>
                Cancel
              </button>
              <button type="button" className={reject ? "danger" : "primary"} autoFocus onClick={() => onConfirm(true)}>
                {reject ? "Reject" : "Accept"} {state.dry.matched.toLocaleString("en-US")}
              </button>
            </div>
          </>
        )}
        {state.step === "ruling" && (
          <p className="settings-muted">
            {state.progress
              ? `Ruled ${state.progress.ruled.toLocaleString("en-US")} of ${state.progress.total.toLocaleString("en-US")}…`
              : "Ruling…"}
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
  return (
    <section className="review-agreement">
      <h3>Judge agreement</h3>
      {report.total.accepted === 0 ? (
        <p className="settings-muted">The judge has accepted nothing in this scope yet.</p>
      ) : (
        <>
          <p className="settings-help">
            How often a person confirmed the judge&rsquo;s acceptances sampled for audit.
            {report.total.pending > 0 && onAudit && (
              <>
                {" "}
                <button type="button" onClick={onAudit}>
                  Audit the {report.total.pending.toLocaleString("en-US")} pending
                </button>
              </>
            )}
          </p>
          <table className="settings-table">
            <thead>
              <tr>
                <th>kind</th>
                <th>accepted</th>
                <th>sampled</th>
                <th>pending</th>
                <th>confirmed</th>
                <th>overturned</th>
                <th>agreement</th>
              </tr>
            </thead>
            <tbody>
              {[...report.kinds, report.total].map((c) => (
                <tr key={c.kind || "(total)"} className={c === report.total ? "review-agreement-total" : undefined}>
                  <td>{c === report.total ? <strong>all kinds</strong> : <code>{c.kind}</code>}</td>
                  <td>{c.accepted}</td>
                  <td>{c.sampled}</td>
                  <td>{c.pending}</td>
                  <td>{c.confirmed}</td>
                  <td>{c.overturned}</td>
                  <td>{percent(c.agreement)}</td>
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
  return (
    <section className="review-rulings">
      <h3 className="settings-subhead">Recent rulings</h3>
      {error && <div className="settings-error">{error}</div>}
      {rulings.length === 0 ? (
        <p className="settings-muted">No rulings yet.</p>
      ) : (
        <table className="settings-table">
          <thead>
            <tr>
              <th>when</th>
              <th>ruling</th>
              <th>by</th>
              <th>selected</th>
              <th>ruled</th>
              <th>reason</th>
              <th aria-label="undo" />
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
                <td className="review-method">{rulingSelection(r)}</td>
                <td>
                  {r.ruled.toLocaleString("en-US")}
                  {r.failed > 0 && (
                    <span className="settings-muted-inline">
                      {" "}
                      ({r.failed.toLocaleString("en-US")} {r.action === "revert" ? "changed" : "failed"})
                    </span>
                  )}
                </td>
                <td>{r.reason || ""}</td>
                <td>
                  {r.reverted ? (
                    <span className="settings-muted-inline" title={r.reverted_by ? `revert ${r.reverted_by}` : undefined}>
                      undone {formatNs(r.reverted_at)}
                    </span>
                  ) : canUndo(r) ? (
                    <button type="button" disabled={undoingId !== undefined} onClick={() => onUndo?.(r)}>
                      {undoingId === r.id ? "Undoing…" : "Undo"}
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
          more
        </button>
      )}
    </section>
  );
}
