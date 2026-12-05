import { useState } from "react";
import { executeErasure, getErasureReport, type ErasureReportResponse, type ErasureResult } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { accessSummary, erasureGate, residueMeaning, tokenNames } from "../lib/erasure";
import { useSystemT, type SystemT } from "../i18n/system";

// ─── Erasure ─────────────────────────────────────────────────────────────────
//
// The most consequential control in this console, and the only one nothing can undo.
// Laid out as the two-pane console of the other pages: the subject and its report on
// the left (the three tiers and the access as sections, each tier's kinds under it),
// the selected part explained on the right, with the erase step always at its foot.
//
// REPORT BEFORE EXECUTE, ALWAYS. The execute path does not exist until a report has been
// shown for the SAME subject: changing the field invalidates it, because otherwise an
// operator could read what would go for one person and confirm the deletion of another.
//
// TYPED CONFIRMATION, NOT A DIALOG. A modal with a red button is dismissed by reflex;
// typing the identifier is the smallest gesture that cannot be made absent-mindedly —
// and the identifier is what matters, since the failure mode is erasing the WRONG
// subject rather than erasing accidentally. The server enforces the same rule.
//
// THE TIERS ARE NEVER SUMMED. They are degrees of reach, not of confidence: a total
// would announce a deletion far larger than the one that happens. So each section
// carries its own count and nothing on the page adds them.

type Section = "deleted" | "kept" | "residue" | "access";

interface Selection {
  section: Section;
  kind?: string;
}

const SECTION_LABEL = {
  deleted: "system.erasure.section.deleted",
  kept: "system.erasure.section.kept",
  residue: "system.erasure.section.residue",
  access: "system.erasure.section.access",
} as const satisfies Record<Section, string>;

// shownKinds is a tier's kinds that hold something, largest first.
export function shownKinds(counts: Record<string, number> | undefined): [string, number][] {
  return Object.entries(counts ?? {})
    .filter(([, n]) => n > 0)
    .sort(([a, x], [b, y]) => y - x || a.localeCompare(b));
}

// accessCount is how many grants an erasure removes: groups left, lists unbound,
// tokens revoked.
export function accessCount(a: ErasureReportResponse["access"]): number {
  return a ? a.groups.length + a.lists.length + a.tokens.length : 0;
}

export default function ErasureView() {
  const t = useSystemT();
  const [subject, setSubject] = useState("");
  const [tenant, setTenant] = useState("");
  const [report, setReport] = useState<ErasureReportResponse | null>(null);
  const [reportedSubject, setReportedSubject] = useState("");
  const [confirm, setConfirm] = useState("");
  const [result, setResult] = useState<ErasureResult | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [sel, setSel] = useState<Selection>({ section: "deleted" });
  const [closed, setClosed] = useState<ReadonlySet<Section>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.erasure.collapsed.tree");

  const gate = erasureGate({ subject, reportedSubject, confirm });
  const stale = Boolean(reportedSubject) && reportedSubject !== subject.trim();

  const runReport = async () => {
    setBusy(true);
    setResult(null);
    try {
      const rep = await getErasureReport(subject.trim(), tenant);
      setReport(rep);
      setReportedSubject(subject.trim());
      setSel({ section: "deleted" });
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
      setReport(null);
      setReportedSubject("");
    } finally {
      setBusy(false);
    }
  };

  const runErase = async () => {
    if (!gate.canExecute) return;
    setBusy(true);
    try {
      const res = await executeErasure(subject.trim(), { dryRun: false, confirm, tenant });
      setResult(res);
      // The report described a state that no longer exists. Clearing it forces a fresh
      // one before anything else can be erased.
      setReport(null);
      setReportedSubject("");
      setConfirm("");
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const toggle = (s: Section) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(s)) n.delete(s);
      else n.add(s);
      return n;
    });

  const sectionItem = (s: Section, count: string, kinds: [string, number][], warn = false) => {
    const isSel = sel.section === s && !sel.kind;
    return (
      <TreeItem
        key={s}
        depth={0}
        className={`onto-section erasure-section-${s}`}
        expandable={kinds.length > 0}
        expanded={!closed.has(s)}
        onToggle={() => toggle(s)}
        selected={isSel}
        onSelect={() => setSel({ section: s })}
        tabbable={isSel}
        name={t(SECTION_LABEL[s])}
        count={<span className={warn ? "etree-count erasure-count-warn" : "etree-count"}>{count}</span>}
      >
        {kinds.map(([k, n]) => {
          const kSel = sel.section === s && sel.kind === k;
          return (
            <TreeItem
              key={k}
              depth={1}
              expandable={false}
              expanded={false}
              onToggle={() => {}}
              selected={kSel}
              onSelect={() => setSel({ section: s, kind: k })}
              tabbable={kSel}
              name={k}
              count={<span className="etree-count">{n}</span>}
            />
          );
        })}
      </TreeItem>
    );
  };

  const tree = (
    <div className="console-pane">
      <form
        className="console-toolbar erasure-lookup"
        onSubmit={(e) => {
          e.preventDefault();
          if (!busy && subject.trim()) void runReport();
        }}
      >
        <input
          value={subject}
          placeholder={t("system.erasure.subjectPlaceholder")}
          aria-label={t("system.erasure.subjectLabel")}
          spellCheck={false}
          onChange={(e) => setSubject(e.target.value)}
        />
        <input
          value={tenant}
          placeholder={t("system.erasure.tenantPlaceholder")}
          aria-label={t("system.erasure.tenantLabel")}
          spellCheck={false}
          onChange={(e) => setTenant(e.target.value)}
        />
        <div className="console-toolbar-actions">
          <button type="submit" className="console-btn console-primary" disabled={busy || !subject.trim()}>
            {busy ? t("system.erasure.reading") : t("system.erasure.report")}
          </button>
          <CollapseButton label={t("system.erasure.reportPane")} onClick={() => setTreeHidden(true)} />
        </div>
      </form>
      <div className="console-tree-box">
        {/* A report for a DIFFERENT subject than the one in the field is stale, and saying
            so is more useful than silently disabling the button. */}
        {stale && (
          <p className="console-tree-note erasure-stale">
            {t.rich("system.erasure.stale", {
              reported: <code>{reportedSubject}</code>,
              subject: <code>{subject.trim() || "…"}</code>,
            })}
          </p>
        )}
        {report ? (
          <ul className="etree" role="tree" aria-label={t("system.erasure.treeLabel", { subject: report.subject })} onKeyDown={treeKeyDown}>
            {sectionItem("deleted", String(report.tier1_covered.total), shownKinds(report.tier1_covered.counts))}
            {sectionItem("kept", String(report.tier2_uncovered.total), shownKinds(report.tier2_uncovered.counts), report.tier2_uncovered.total > 0)}
            {sectionItem(
              "residue",
              report.tier3_residue.sessions_examined === 0
                ? "?"
                : `${report.tier3_residue.truncated ? "≥" : ""}${report.tier3_residue.rows}`,
              [],
              report.tier3_residue.rows > 0 || report.tier3_residue.sessions_examined === 0,
            )}
            {report.access &&
              sectionItem(
                "access",
                String(accessCount(report.access)),
                (
                  [
                    [t("system.erasure.meta.groups"), report.access.groups.length],
                    [t("system.erasure.meta.lists"), report.access.lists.length],
                    [t("system.erasure.meta.tokens"), report.access.tokens.length],
                  ] as [string, number][]
                ).filter(([, n]) => n > 0),
              )}
          </ul>
        ) : (
          <p className="console-tree-note">
            {result ? t("system.erasure.erasedNote") : t("system.erasure.start")}
          </p>
        )}
      </div>
    </div>
  );

  const crumbs = [
    { label: t("system.erasure.title") },
    ...(report ? [{ label: report.tenant || t("system.erasure.ownTenant") }, { label: report.subject }] : result ? [{ label: result.subject }] : []),
  ];

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.erasure.title")}</h2>
        <span className="settings-muted">
          {t.rich("system.erasure.subtitle", { warning: <strong>{t("system.erasure.cannotUndo")}</strong> })}
        </span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={380}
        minLeftWidth={280}
        minRightWidth={420}
        storageKey="loomcycle.split.erasure"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("system.erasure.reportPane")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          <div className="console-detail">
            <DetailHeader crumbs={crumbs} />
            <div className="console-detail-body">
              {result && <ErasedResult result={result} />}
              {report ? (
                <>
                  {report.errors && report.errors.length > 0 && (
                    <div className="settings-error">
                      {t("system.erasure.incomplete", { errors: report.errors.join("; ") })}
                    </div>
                  )}
                  <SectionDetail report={report} sel={sel} />
                  {report.notes && report.notes.length > 0 && (
                    <>
                      <div className="console-section-label">{t("system.erasure.notes")}</div>
                      <ul className="erasure-notes">
                        {report.notes.map((n) => (
                          <li key={n}>{n}</li>
                        ))}
                      </ul>
                    </>
                  )}
                  <div className="console-section-label erasure-erase-label">{t("system.erasure.erase")}</div>
                  <div className="erasure-confirm">
                    <label>
                      <span>
                        {t.rich("system.erasure.typeToConfirm", { subject: <code>{report.subject}</code> })}
                      </span>
                      <input value={confirm} spellCheck={false} onChange={(e) => setConfirm(e.target.value)} />
                    </label>
                    <button
                      type="button"
                      className="danger-btn"
                      disabled={busy || !gate.canExecute}
                      title={gate.canExecute ? undefined : gateHint(gate.reason, t)}
                      onClick={() => void runErase()}
                    >
                      {t("system.erasure.erasePermanently")}
                    </button>
                  </div>
                  <p className="settings-muted">{t("system.erasure.eraseHelp")}</p>
                </>
              ) : (
                !result && <ErasureAbout />
              )}
            </div>
          </div>
        </div>
      </Splitter>
    </div>
  );
}

function ErasureAbout() {
  const t = useSystemT();
  return (
    <>
      <p className="settings-help">
        {t.rich("system.erasure.about", { warning: <strong>{t("system.erasure.aboutWarning")}</strong> })}
      </p>
      <p className="settings-help settings-muted">{t("system.erasure.aboutTenant")}</p>
    </>
  );
}

function SectionDetail({ report, sel }: { report: ErasureReportResponse; sel: Selection }) {
  const t = useSystemT();
  switch (sel.section) {
    case "deleted":
    case "kept": {
      const tier = sel.section === "deleted" ? report.tier1_covered : report.tier2_uncovered;
      const kinds = shownKinds(tier.counts);
      return (
        <>
          <div className="console-section-label">
            {t(SECTION_LABEL[sel.section])} · {tier.total}
          </div>
          <p className="settings-help">
            {sel.section === "deleted" ? t("system.erasure.deletedHelp") : t("system.erasure.keptHelp")}
          </p>
          {kinds.length > 0 ? (
            <dl className="console-meta-grid">
              {kinds.map(([k, n]) => (
                <div key={k} className={sel.kind === k ? "erasure-kind-current" : undefined}>
                  <dt>{k}</dt>
                  <dd>{n}</dd>
                </div>
              ))}
            </dl>
          ) : (
            <p className="settings-muted">{t("system.erasure.nothing")}</p>
          )}
        </>
      );
    }
    case "residue": {
      const r = report.tier3_residue;
      return (
        <>
          <div className="console-section-label">{t(SECTION_LABEL.residue)}</div>
          <p className="settings-help">{residueMeaning(r, t)}</p>
          <MetaGrid
            rows={[
              [t("system.erasure.meta.sessionsExamined"), String(r.sessions_examined)],
              [
                t("system.erasure.meta.rows"),
                r.sessions_examined === 0
                  ? null
                  : r.truncated
                    ? t("system.erasure.atLeast", { count: r.rows })
                    : String(r.rows),
              ],
              [t("system.erasure.meta.scopes"), r.scopes && r.scopes.length > 0 ? r.scopes.join(" · ") : null],
            ]}
          />
        </>
      );
    }
    case "access": {
      const a = report.access;
      return (
        <>
          <div className="console-section-label">{t(SECTION_LABEL.access)}</div>
          <p className="settings-help">{t("system.erasure.accessHelp")}</p>
          <MetaGrid
            rows={[
              [t("system.erasure.meta.groups"), a && a.groups.length > 0 ? a.groups.join(", ") : null],
              [t("system.erasure.meta.lists"), a && a.lists.length > 0 ? a.lists.join(", ") : null],
              [t("system.erasure.meta.tokens"), a && a.tokens.length > 0 ? tokenNames(a.tokens) : null],
            ]}
          />
          {!accessSummary(a, t) && <p className="settings-muted">{t("system.erasure.none")}</p>}
        </>
      );
    }
  }
}

function ErasedResult({ result }: { result: ErasureResult }) {
  const t = useSystemT();
  const deleted = Object.entries(result.deleted);
  const retained = Object.entries(result.retained);
  return (
    <>
      <div className="console-section-label">{t("system.erasure.erased", { subject: result.subject })}</div>
      <div className="settings-flash">
        {deleted.length > 0 ? deleted.map(([k, n]) => `${k} ${n}`).join(" · ") : t("system.erasure.nothingDeleted")}
      </div>
      <MetaGrid
        rows={[
          [
            result.dry_run ? t("system.erasure.meta.wouldRemoveAccess") : t("system.erasure.meta.removedAccess"),
            accessSummary(result.access, t) || null,
          ],
          [t("system.erasure.meta.kept"), retained.length > 0 ? retained.map(([k, why]) => `${k} (${why})`).join("; ") : null],
        ]}
      />
      {result.errors && result.errors.length > 0 && <div className="settings-error">{result.errors.join("; ")}</div>}
    </>
  );
}

// gateHint explains a disabled erase button. Silence would read as a broken control.
function gateHint(reason: string, t: SystemT): string {
  switch (reason) {
    case "no-subject":
      return t("system.erasure.gate.noSubject");
    case "no-report":
      return t("system.erasure.gate.noReport");
    case "report-is-for-another-subject":
      return t("system.erasure.gate.otherSubject");
    default:
      return t("system.erasure.gate.confirm");
  }
}
