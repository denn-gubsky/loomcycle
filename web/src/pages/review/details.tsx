import { forwardRef, type ReactNode } from "react";
import { Link } from "react-router-dom";
import type { ReviewScope, ReviewStatement } from "../../api";
import { auditOf, groupLabel, judgeOf, type ReviewGroup } from "../../lib/review";
import { DetailHeader, MetaGrid, type Crumb } from "../../components/console/parts";
import { docHref, formatNs } from "./parts";
import { proposalText } from "./ReviewTree";

// The Review page's detail pane, one view per thing selected on the left: a
// proposal, a group, the checked proposals, or nothing (the page's explanation and
// its reports). Every ruling lives in a view's header; the left pane rules nothing.

export function Overview({ auditing, children }: { auditing: boolean; children?: ReactNode }) {
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Review" }]} />
      <div className="console-detail-body review-overview">
        <p className="settings-help">
          Proposed statements waiting for a ruling. Accept or reject them one at a time, by group, by
          what you check, or every one the filters match; each bulk ruling is counted first and can be
          undone while nothing has changed the statements since.
        </p>
        <p className="settings-help">
          Keys: <kbd>j</kbd>/<kbd>k</kbd> move, <kbd>a</kbd> accept, <kbd>r</kbd> reject, <kbd>e</kbd>{" "}
          evidence.
        </p>
        {auditing && (
          <p className="settings-help">
            The judge&rsquo;s acceptances sampled for audit. Confirm one the judge got right; overturn one it
            got wrong. Each answer counts toward the judge&rsquo;s agreement rate below.
          </p>
        )}
        {children}
      </div>
    </div>
  );
}

function End({ title, id, href }: { title?: string; id: string; href?: string }) {
  const text = title || id;
  return href ? <Link to={href}>{text}</Link> : <>{text}</>;
}

export const ProposalDetail = forwardRef<
  HTMLDivElement,
  {
    s: ReviewStatement;
    scope: ReviewScope;
    group?: ReviewGroup;
    onSelectGroup?: () => void;
    // Absent while a ruling is running.
    onAccept?: () => void;
    onReject?: () => void;
    onEvidence: () => void;
  }
>(function ProposalDetail({ s, scope, group, onSelectGroup, onAccept, onReject, onEvidence }, evidenceRef) {
  const judge = judgeOf(s);
  const audit = auditOf(s);
  const quotes = s.evidence ?? [];
  const more = Math.max(0, (s.evidence_count ?? quotes.length) - quotes.length);
  // A judge's acceptance awaiting audit is ruled as an audit: confirm keeps it as a
  // person's ruling, overturn rejects it with a reason.
  const auditing = audit === "pending" && s.status === "asserted";
  const crumbs: Crumb[] = [
    ...(group ? [{ label: groupLabel(group), onClick: onSelectGroup }] : []),
    { label: s.from_title || s.from_id, title: proposalText(s) },
  ];
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={crumbs}
        actions={
          <>
            <button
              type="button"
              className="console-primary"
              disabled={!onAccept}
              onClick={onAccept}
              title={auditing ? "The judge was right: keep it, as a person's ruling" : "Accept this statement"}
            >
              {auditing ? "Confirm" : "Accept"}
            </button>
            <button
              type="button"
              className="danger"
              disabled={!onReject}
              onClick={onReject}
              title={auditing ? "The judge was wrong: reject it, with a reason" : "Reject this statement, with a reason"}
            >
              {auditing ? "Overturn…" : "Reject…"}
            </button>
            <button type="button" onClick={onEvidence} title="Go to the evidence (e)">
              Evidence
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["kind", <code>{s.kind}</code>],
            ["from", <End title={s.from_title} id={s.from_id} href={docHref(s.from_document_id, scope)} />],
            ["to", <End title={s.to_title} id={s.to_id} href={docHref(s.to_document_id, scope)} />],
            ["method", s.method && <span className="review-method">{s.method}</span>],
            ["actor", s.actor],
            ["confidence", typeof s.confidence === "number" && s.confidence.toFixed(2)],
            [
              "judge",
              judge && (
                <span className={`review-judge ${judge.verdict}`}>
                  {judge.verdict}
                  {typeof judge.confidence === "number" && ` ${judge.confidence.toFixed(2)}`}
                </span>
              ),
            ],
            ["audit", audit && <span className={`review-audit ${audit}`}>{audit}</span>],
            ["rationale", judge?.rationale && <span className="review-rationale">{judge.rationale}</span>],
            ["status", s.status],
            ["created", formatNs(s.created_at)],
          ]}
        />
        <section className="review-evidence" ref={evidenceRef} tabIndex={-1} aria-label="evidence">
          <div className="console-section-label">evidence</div>
          {quotes.length === 0 ? (
            <p className="settings-muted">none</p>
          ) : (
            <ul>
              {quotes.map((q) => (
                <li key={q.id}>
                  &ldquo;{q.quote}&rdquo;
                  {q.part === "title" && <span className="review-part"> (title)</span>}
                  {q.stale && <span className="review-stale"> (source changed)</span>}
                </li>
              ))}
              {more > 0 && <li className="settings-muted-inline">+{more} more</li>}
            </ul>
          )}
        </section>
      </div>
    </div>
  );
});

const SAMPLE = 5;

export function GroupDetail({
  g,
  rows,
  busy,
  onAccept,
  onReject,
  onSelectShown,
  onFocus,
}: {
  g: ReviewGroup;
  // Its proposals loaded so far (the first page once opened).
  rows: ReviewStatement[];
  busy: boolean;
  onAccept: () => void;
  onReject: () => void;
  onSelectShown: () => void;
  onFocus: (id: string) => void;
}) {
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: groupLabel(g) }]}
        actions={
          g.filter ? (
            <>
              {rows.length > 0 && (
                <button type="button" onClick={onSelectShown} title="Check the proposals loaded in this group">
                  select shown
                </button>
              )}
              <button type="button" className="console-primary" disabled={busy} onClick={onAccept}>
                Accept group
              </button>
              <button type="button" className="danger" disabled={busy} onClick={onReject}>
                Reject group…
              </button>
            </>
          ) : undefined
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["proposals", g.count.toLocaleString("en-US")],
            ["kind", <code>{g.kind || "(no kind)"}</code>],
            ["method", g.method || "(no method)"],
            ["under", g.fromPathPrefix || "(not filed)"],
            ["judge", g.judgeVerdict ? <span className={`review-judge ${g.judgeVerdict}`}>{g.judgeVerdict}</span> : "not judged"],
          ]}
        />
        {!g.filter && (
          <p className="settings-muted">
            The server sent no filter for this group, so it cannot be listed or ruled on its own here.
            Switch to the list view to rule its rows.
          </p>
        )}
        {g.filter && (
          <p className="settings-help">
            A group ruling is counted first: you confirm the number it takes before anything is ruled.
          </p>
        )}
        {rows.length > 0 && (
          <>
            <div className="console-section-label">sample</div>
            <ul className="review-sample">
              {rows.slice(0, SAMPLE).map((s) => (
                <li key={s.id}>
                  <button type="button" className="review-link" onClick={() => onFocus(s.id)}>
                    {proposalText(s)}
                  </button>
                </li>
              ))}
              {g.count > SAMPLE && (
                <li className="settings-muted-inline">+{(g.count - Math.min(rows.length, SAMPLE)).toLocaleString("en-US")} more</li>
              )}
            </ul>
          </>
        )}
      </div>
    </div>
  );
}

export function SelectionDetail({
  rows,
  count,
  limit,
  busy,
  onAccept,
  onReject,
  onClear,
  onFocus,
}: {
  // The checked proposals still loaded (a checked row that left the screen is not).
  rows: ReviewStatement[];
  count: number;
  limit: number;
  busy: boolean;
  onAccept: () => void;
  onReject: () => void;
  onClear: () => void;
  onFocus: (id: string) => void;
}) {
  // A ruling names at most `limit` statements by id; more is a filter's job.
  const tooMany = count > limit;
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: `${count.toLocaleString("en-US")} selected` }]}
        actions={
          <>
            <button type="button" onClick={onClear}>
              Clear
            </button>
            <button type="button" className="console-primary" disabled={busy || tooMany} onClick={onAccept}>
              Accept selected
            </button>
            <button type="button" className="danger" disabled={busy || tooMany} onClick={onReject}>
              Reject selected…
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        {tooMany && (
          <p className="review-warn">
            At most {limit.toLocaleString("en-US")} by hand; use a group or all matching.
          </p>
        )}
        <ul className="review-sample">
          {rows.map((s) => (
            <li key={s.id}>
              <button type="button" className="review-link" onClick={() => onFocus(s.id)}>
                {proposalText(s)}
              </button>
            </li>
          ))}
        </ul>
      </div>
    </div>
  );
}
