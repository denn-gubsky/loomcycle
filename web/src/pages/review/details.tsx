import { forwardRef, type ReactNode } from "react";
import { Link } from "react-router-dom";
import type { ReviewScope, ReviewStatement } from "../../api";
import { auditOf, groupLabel, judgeOf, type ReviewGroup } from "../../lib/review";
import { DetailHeader, MetaGrid, type Crumb } from "../../components/console/parts";
import { useFormat } from "@loomcycle/i18n";
import { useKnowledgeT } from "../../i18n/knowledge";
import { docHref, formatNs } from "./parts";
import { fixed2, proposalText, verdictWord } from "./ReviewTree";

// The Review page's detail pane, one view per thing selected on the left: a
// proposal, a group, the checked proposals, or nothing (the page's explanation and
// its reports). Every ruling lives in a view's header; the left pane rules nothing.

export function Overview({ auditing, children }: { auditing: boolean; children?: ReactNode }) {
  const t = useKnowledgeT();
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("knowledge.review.page.title") }]} />
      <div className="console-detail-body review-overview">
        <p className="settings-help">{t("knowledge.review.overview.help")}</p>
        <p className="settings-help">
          {t.rich("knowledge.review.overview.keys", {
            j: <kbd>{/* i18n-allow: keyboard key */}j</kbd>,
            k: <kbd>{/* i18n-allow: keyboard key */}k</kbd>,
            a: <kbd>{/* i18n-allow: keyboard key */}a</kbd>,
            r: <kbd>{/* i18n-allow: keyboard key */}r</kbd>,
            e: <kbd>{/* i18n-allow: keyboard key */}e</kbd>,
          })}
        </p>
        {auditing && <p className="settings-help">{t("knowledge.review.overview.auditing")}</p>}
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
  const t = useKnowledgeT();
  const fmt = useFormat();
  const judge = judgeOf(s);
  const audit = auditOf(s);
  const quotes = s.evidence ?? [];
  const more = Math.max(0, (s.evidence_count ?? quotes.length) - quotes.length);
  // A judge's acceptance awaiting audit is ruled as an audit: confirm keeps it as a
  // person's ruling, overturn rejects it with a reason.
  const auditing = audit === "pending" && s.status === "asserted";
  const crumbs: Crumb[] = [
    ...(group ? [{ label: groupLabel(group, t), onClick: onSelectGroup }] : []),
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
              title={t(auditing ? "knowledge.review.proposal.confirmTitle" : "knowledge.review.proposal.acceptTitle")}
            >
              {t(auditing ? "knowledge.review.proposal.confirm" : "knowledge.review.proposal.accept")}
            </button>
            <button
              type="button"
              className="danger"
              disabled={!onReject}
              onClick={onReject}
              title={t(auditing ? "knowledge.review.proposal.overturnTitle" : "knowledge.review.proposal.rejectTitle")}
            >
              {t(auditing ? "knowledge.review.proposal.overturn" : "knowledge.review.proposal.reject")}
            </button>
            <button type="button" onClick={onEvidence} title={t("knowledge.review.proposal.evidenceTitle")}>
              {t("knowledge.review.proposal.evidence")}
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("knowledge.review.meta.kind"), <code>{s.kind}</code>],
            [
              t("knowledge.review.meta.from"),
              <End title={s.from_title} id={s.from_id} href={docHref(s.from_document_id, scope)} />,
            ],
            [t("knowledge.review.meta.to"), <End title={s.to_title} id={s.to_id} href={docHref(s.to_document_id, scope)} />],
            [t("knowledge.review.meta.method"), s.method && <span className="review-method">{s.method}</span>],
            [t("knowledge.review.meta.actor"), s.actor],
            [t("knowledge.review.meta.confidence"), typeof s.confidence === "number" && fixed2(fmt, s.confidence)],
            [
              t("knowledge.review.meta.judge"),
              judge && (
                <span className={`review-judge ${judge.verdict}`}>
                  {verdictWord(t, judge.verdict)}
                  {typeof judge.confidence === "number" && ` ${fixed2(fmt, judge.confidence)}`}
                </span>
              ),
            ],
            [
              t("knowledge.review.meta.audit"),
              audit && <span className={`review-audit ${audit}`}>{t(`knowledge.review.audit.${audit}`)}</span>,
            ],
            [t("knowledge.review.meta.rationale"), judge?.rationale && <span className="review-rationale">{judge.rationale}</span>],
            [t("knowledge.review.meta.status"), s.status && t.dynamic(`knowledge.review.status.${s.status}`, s.status)],
            [t("knowledge.review.meta.created"), formatNs(s.created_at)],
          ]}
        />
        <section className="review-evidence" ref={evidenceRef} tabIndex={-1} aria-label={t("knowledge.review.proposal.evidenceLabel")}>
          <div className="console-section-label">{t("knowledge.review.proposal.evidenceLabel")}</div>
          {quotes.length === 0 ? (
            <p className="settings-muted">{t("knowledge.review.proposal.noEvidence")}</p>
          ) : (
            <ul>
              {quotes.map((q) => (
                <li key={q.id}>
                  “{q.quote}”
                  {q.part === "title" && <span className="review-part"> {t("knowledge.review.quote.title")}</span>}
                  {q.stale && <span className="review-stale"> {t("knowledge.review.quote.stale")}</span>}
                </li>
              ))}
              {more > 0 && <li className="settings-muted-inline">{t("knowledge.review.proposal.more", { count: more })}</li>}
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
  const t = useKnowledgeT();
  const fmt = useFormat();
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: groupLabel(g, t) }]}
        actions={
          g.filter ? (
            <>
              {rows.length > 0 && (
                <button type="button" onClick={onSelectShown} title={t("knowledge.review.group.selectShownTitle")}>
                  {t("knowledge.review.group.selectShown")}
                </button>
              )}
              <button type="button" className="console-primary" disabled={busy} onClick={onAccept}>
                {t("knowledge.review.group.accept")}
              </button>
              <button type="button" className="danger" disabled={busy} onClick={onReject}>
                {t("knowledge.review.group.reject")}
              </button>
            </>
          ) : undefined
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("knowledge.review.meta.proposals"), fmt.number(g.count)],
            [t("knowledge.review.meta.kind"), <code>{g.kind || t("knowledge.review.group.noKind")}</code>],
            [t("knowledge.review.meta.method"), g.method || t("knowledge.review.group.noMethod")],
            [t("knowledge.review.meta.under"), g.fromPathPrefix || t("knowledge.review.group.notFiled")],
            [
              t("knowledge.review.meta.judge"),
              g.judgeVerdict ? (
                <span className={`review-judge ${g.judgeVerdict}`}>{verdictWord(t, g.judgeVerdict)}</span>
              ) : (
                t("knowledge.review.group.notJudged")
              ),
            ],
          ]}
        />
        {!g.filter && (
          <p className="settings-muted">{t("knowledge.review.group.noFilter")}</p>
        )}
        {g.filter && (
          <p className="settings-help">{t("knowledge.review.group.countedFirst")}</p>
        )}
        {rows.length > 0 && (
          <>
            <div className="console-section-label">{t("knowledge.review.group.sample")}</div>
            <ul className="review-sample">
              {rows.slice(0, SAMPLE).map((s) => (
                <li key={s.id}>
                  <button type="button" className="review-link" onClick={() => onFocus(s.id)}>
                    {proposalText(s)}
                  </button>
                </li>
              ))}
              {g.count > SAMPLE && (
                <li className="settings-muted-inline">
                  {t("knowledge.review.proposal.more", { count: g.count - Math.min(rows.length, SAMPLE) })}
                </li>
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
  const t = useKnowledgeT();
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("knowledge.review.selected.crumb", { count }) }]}
        actions={
          <>
            <button type="button" onClick={onClear}>
              {t("knowledge.review.selected.clear")}
            </button>
            <button type="button" className="console-primary" disabled={busy || tooMany} onClick={onAccept}>
              {t("knowledge.review.selected.accept")}
            </button>
            <button type="button" className="danger" disabled={busy || tooMany} onClick={onReject}>
              {t("knowledge.review.selected.reject")}
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        {tooMany && (
          <p className="review-warn">{t("knowledge.review.selected.tooMany", { count: limit })}</p>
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
