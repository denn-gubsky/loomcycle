import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useSearchParams } from "react-router-dom";
import { useFocusTenant, usePrincipal, useUserId } from "../components/Layout";
import Splitter from "../components/Splitter";
import { CollapseButton, PaneRail, usePersistedFlag } from "../components/console/parts";
import {
  getJudgeAgreement,
  listReviewQueue,
  listRulings,
  revertRuling,
  ruleStatements,
  type JudgeAgreementResponse,
  type ReviewFilter,
  type ReviewStatement,
  type RulingRecord,
} from "../api";
import { RULING_CHUNK, runRuling, undoRulings } from "@loomcycle/explorer";
import { useKnowledgeT } from "../i18n/knowledge";
import {
  auditFilter,
  auditOf,
  filtersFromSearch,
  groupLabel,
  groupsFromSummary,
  reviewKey,
  reviewScopeFromSearch,
  reviewScopeId,
  rulingSummary,
  searchFromFilters,
  undoSummary,
  type ReviewGroup,
} from "../lib/review";
import {
  errText,
  JudgeAgreement,
  noReviewRights,
  RecentRulings,
  ReviewNoRights,
  RuleDialog,
  UndoToast,
  type DialogState,
  type RuleTarget,
  type ToastState,
} from "./review/parts";
import { activeFilters, FilterChips, FilterForm } from "./review/Filters";
import ReviewTree, { matchesQuick, proposalText, type RowsState } from "./review/ReviewTree";
import { GroupDetail, Overview, ProposalDetail, SelectionDetail } from "./review/details";

// The Review page (/review): the scope's proposed statements, grouped as the queue's
// summary groups them, ruled on one at a time, by group, by what is checked, or all
// at once (RFC FS P1) — laid out as the two-pane console of the Ontology, Documents
// and Memory pages: the queue on the left, what is selected and its rulings on the
// right. Everything it does goes through the review routes, which decide who may see
// and who may rule; a member without the `review` grant gets their refusal.

const PAGE = 50;
// How many earlier rulings the list shows per page.
const RULINGS_PAGE = 10;

function isEditing(t: EventTarget | null): boolean {
  if (!(t instanceof HTMLElement)) return false;
  return t.isContentEditable || ["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName);
}

// What the detail pane shows: the focused proposal, a group, the checked
// proposals, or (null) the page's explanation and reports.
type Detail = { kind: "proposal" } | { kind: "group"; key: string } | { kind: "selection" } | null;

export default function ReviewView() {
  const t = useKnowledgeT();
  const [params, setParams] = useSearchParams();
  const tenant = useFocusTenant() || undefined;
  const pickedUser = useUserId();
  const principal = usePrincipal();
  const filter = useMemo(() => filtersFromSearch(params), [params]);
  const scope = reviewScopeFromSearch(params);
  const view = params.get("view") === "list" ? "list" : "groups";
  // The subject picker's choice, for a user-scope review of someone else's
  // documents; undefined for the tenant scope and for the viewer's own.
  const scopeId = reviewScopeId(scope, pickedUser || undefined, principal?.subject);
  const filterKey = searchFromFilters(filter).toString();

  const [reload, setReload] = useState(0);
  const [summary, setSummary] = useState<{ groups: ReviewGroup[]; total: number } | null>(null);
  const [loadErr, setLoadErr] = useState<unknown>(undefined);
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const [groupRows, setGroupRows] = useState<Record<string, RowsState>>({});
  const [listRows, setListRows] = useState<RowsState>({ rows: [], loading: false });
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  const [focusId, setFocusId] = useState<string | undefined>(undefined);
  const [detail, setDetail] = useState<Detail>(null);
  const [quick, setQuick] = useState("");
  const [filtersOpen, setFiltersOpen] = useState(false);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.review.collapsed.tree");
  const [dialog, setDialog] = useState<DialogState | null>(null);
  const [toast, setToast] = useState<ToastState | null>(null);
  const confirmRef = useRef<((ok: boolean) => void) | null>(null);
  const evidenceRef = useRef<HTMLDivElement | null>(null);
  const [evidenceAsk, setEvidenceAsk] = useState(0);

  const api = useMemo(
    () => ({
      rule: (req: Parameters<typeof ruleStatements>[0]) => ruleStatements(req, tenant),
    }),
    [tenant],
  );

  // A new filter, scope or ruling: the summary again, and every open group's
  // first page.
  useEffect(() => {
    let cancelled = false;
    setLoadErr(undefined);
    listReviewQueue(filter, { summarize: true, scope, scopeId, tenant })
      .then((r) => {
        if (cancelled) return;
        setSummary({ groups: groupsFromSummary(r.summary, filter), total: r.total ?? 0 });
      })
      .catch((e) => !cancelled && (setSummary(null), setLoadErr(e)));
    return () => {
      cancelled = true;
    };
  }, [filterKey, scope, scopeId, tenant, reload]); // eslint-disable-line react-hooks/exhaustive-deps

  // The scope's earlier rulings, newest first, again after each ruling or undo.
  const [rulings, setRulings] = useState<{ rows: RulingRecord[]; next?: string; error?: string }>({ rows: [] });
  const [undoingId, setUndoingId] = useState<string | undefined>(undefined);
  const loadRulings = useCallback(
    async (after?: string) => {
      try {
        const r = await listRulings({ limit: RULINGS_PAGE, after, scope, scopeId, tenant });
        setRulings((cur) => ({
          rows: [...(after ? cur.rows : []), ...(r.rulings ?? [])],
          next: r.next_cursor || undefined,
        }));
      } catch (e) {
        setRulings((cur) => ({ ...cur, error: errText(e) }));
      }
    },
    [scope, scopeId, tenant],
  );
  useEffect(() => {
    void loadRulings();
  }, [loadRulings, reload]);

  // The judge's agreement report: an operator's, so a member's 403 just
  // leaves it out.
  const [agreement, setAgreement] = useState<JudgeAgreementResponse | null>(null);
  useEffect(() => {
    let cancelled = false;
    getJudgeAgreement({ scope, scopeId, tenant })
      .then((r) => !cancelled && setAgreement(r))
      .catch(() => !cancelled && setAgreement(null));
    return () => {
      cancelled = true;
    };
  }, [scope, scopeId, tenant, reload]);

  const loadRows = useCallback(
    async (f: ReviewFilter, after?: string): Promise<RowsState> => {
      try {
        const r = await listReviewQueue(f, { limit: PAGE, after, scope, scopeId, tenant });
        return { rows: r.statements ?? [], next: r.next_cursor || undefined, loading: false };
      } catch (e) {
        return { rows: [], loading: false, error: errText(e) };
      }
    },
    [scope, scopeId, tenant],
  );

  // A group's first page: when it is opened, and again with each new summary.
  const loadGroup = useCallback(
    (g: ReviewGroup) => {
      if (!g.filter) return;
      setGroupRows((cur) => ({ ...cur, [g.key]: { ...(cur[g.key] ?? { rows: [] }), loading: true } }));
      void loadRows(g.filter).then((st) => setGroupRows((cur) => ({ ...cur, [g.key]: st })));
    },
    [loadRows],
  );
  const openRef = useRef(open);
  openRef.current = open;
  useEffect(() => {
    if (view !== "groups" || !summary) return;
    for (const g of summary.groups) if (openRef.current.has(g.key)) loadGroup(g);
  }, [summary, view, loadGroup]);

  useEffect(() => {
    if (view !== "list") return;
    let cancelled = false;
    setListRows((cur) => ({ ...cur, loading: true }));
    void loadRows(filter).then((st) => !cancelled && setListRows(st));
    return () => {
      cancelled = true;
    };
  }, [view, filterKey, scope, scopeId, tenant, reload, loadRows]); // eslint-disable-line react-hooks/exhaustive-deps

  // Every loaded proposal, and the ones on screen in screen order: what j/k walk.
  const loaded = useMemo<ReviewStatement[]>(
    () => (view === "list" ? listRows.rows : Object.values(groupRows).flatMap((st) => st.rows)),
    [view, listRows, groupRows],
  );
  const visible = useMemo<ReviewStatement[]>(() => {
    const rows =
      view === "list"
        ? listRows.rows
        : (summary?.groups ?? []).flatMap((g) => (open.has(g.key) ? groupRows[g.key]?.rows ?? [] : []));
    return rows.filter((s) => matchesQuick(s, quick));
  }, [view, listRows, summary, open, groupRows, quick]);

  // A selection outlives a reload only for rows still on screen.
  useEffect(() => {
    const ids = new Set(visible.map((s) => s.id));
    setSelected((cur) => {
      const next = new Set([...cur].filter((id) => ids.has(id)));
      return next.size === cur.size ? cur : next;
    });
  }, [visible]);

  // The selection view closes with its last check; the focused proposal (if any)
  // comes back.
  useEffect(() => {
    if (detail?.kind === "selection" && selected.size === 0) setDetail(focusId ? { kind: "proposal" } : null);
  }, [detail, selected, focusId]);

  // "e" asks for the evidence: once the proposal's detail is on screen, focus it.
  useEffect(() => {
    if (evidenceAsk === 0) return;
    evidenceRef.current?.focus();
    evidenceRef.current?.scrollIntoView?.({ block: "nearest" });
  }, [evidenceAsk]);

  const applyFilter = (f: ReviewFilter) => setParams(searchFromFilters(f, params));
  const setParam = (k: string, v: string | undefined) => {
    const p = new URLSearchParams(params);
    if (v) p.set(k, v);
    else p.delete(k);
    setParams(p);
  };

  // ---- ruling ----

  const startRuling = (action: "accept" | "reject", target: RuleTarget, reason = "") => {
    setDialog({ action, target, step: "reason", reason });
  };

  const execute = async (d: DialogState) => {
    setDialog({ ...d, step: d.target.confirm ? "counting" : "ruling", error: undefined });
    const out = await runRuling(
      api,
      { ...d.target.selection, action: d.action, reason: d.reason.trim() || undefined, scope, scopeId },
      {
        confirm: d.target.confirm
          ? (dry, why) =>
              new Promise<boolean>((resolve) => {
                confirmRef.current = resolve;
                setDialog((cur) => (cur ? { ...cur, step: "confirm", dry, why } : cur));
              })
          : undefined,
        onProgress: (progress) => setDialog((cur) => (cur ? { ...cur, step: "ruling", progress } : cur)),
      },
    );
    confirmRef.current = null;
    if (out.rulingIds.length > 0 || out.error === undefined) {
      setDialog(null);
      if (out.total > 0 || out.rulingIds.length > 0) {
        const failed = out.error !== undefined ? ` ${t("knowledge.review.toast.stopped", { error: errText(out.error) })}` : "";
        setToast({ text: rulingSummary(d.action, out, t) + failed, rulingIds: out.rulingIds, scope, scopeId });
        setSelected(new Set());
        setReload((n) => n + 1);
      } else if (!out.cancelled) {
        setToast({ text: t("knowledge.review.toast.nothing"), rulingIds: [], scope });
      }
      return;
    }
    // Nothing was ruled and a call failed: keep the dialog open with the error.
    setDialog({ ...d, step: "reason", error: out.error });
  };

  // ruleFocused rules on one proposal the way the keys do: accept at once (the toast
  // can undo it), reject through the reason dialog. The next row takes the focus, so
  // a run of rulings reviews down the list. A judge's acceptance awaiting audit is
  // ruled as an audit, through the dialog, as its row's Confirm / Overturn did.
  const ruleOne = (action: "accept" | "reject", s: ReviewStatement, fromKeys: boolean) => {
    const at = visible.findIndex((x) => x.id === s.id);
    const next = visible[at + 1]?.id ?? visible[at - 1]?.id;
    if (!fromKeys && auditOf(s) === "pending" && s.status === "asserted") {
      startRuling(action, {
        label: t("knowledge.review.target.judgeAcceptance", { proposal: proposalText(s) }),
        selection: { ids: [s.id] },
        confirm: false,
      });
      return;
    }
    const target: RuleTarget = { label: t("knowledge.review.target.one"), selection: { ids: [s.id] }, confirm: false };
    setFocusId(next);
    if (action === "accept") void execute({ action: "accept", target, step: "ruling", reason: "" });
    else startRuling("reject", target);
  };

  const tr = t;
  const undo = async () => {
    if (!toast) return;
    const t = toast;
    setToast({ ...t, undoing: true });
    const u = await undoRulings((id) => revertRuling(id, { scope: t.scope, scopeId: t.scopeId, tenant }), t.rulingIds);
    setToast({ ...t, undoing: false, undone: true, text: undoSummary(u, tr) });
    setReload((n) => n + 1);
  };

  // Undo one earlier ruling from the list.
  const undoListed = async (r: RulingRecord) => {
    setUndoingId(r.id);
    const u = await undoRulings((id) => revertRuling(id, { scope, scopeId, tenant }), [r.id]);
    setUndoingId(undefined);
    setToast({ text: undoSummary(u, t), rulingIds: [], scope, scopeId });
    setReload((n) => n + 1);
  };

  const focusProposal = (id: string) => {
    setFocusId(id);
    setDetail({ kind: "proposal" });
  };

  // ---- keyboard ----

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (dialog) return;
      const index = visible.findIndex((s) => s.id === focusId);
      const act = reviewKey(
        { key: e.key, ctrlKey: e.ctrlKey, metaKey: e.metaKey, altKey: e.altKey, editing: isEditing(e.target) },
        index,
        visible.length,
      );
      if (!act) return;
      e.preventDefault();
      const s = visible[act.index];
      switch (act.type) {
        case "move":
          focusProposal(s.id);
          document.querySelector(`[data-statement="${CSS.escape(s.id)}"]`)?.scrollIntoView?.({ block: "nearest" });
          return;
        case "expand":
          setDetail({ kind: "proposal" });
          setEvidenceAsk((n) => n + 1);
          return;
        case "accept":
          ruleOne("accept", s, true);
          return;
        case "reject":
          ruleOne("reject", s, true);
          return;
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  // ---- render ----

  if (noReviewRights(loadErr)) {
    return (
      <div className="console-page review-page">
        <div className="console-title">
          <h2>{t("knowledge.review.page.title")}</h2>
        </div>
        <ReviewNoRights message={errText(loadErr)} />
      </div>
    );
  }

  const toggle = (set: ReadonlySet<string>, id: string) => {
    const next = new Set(set);
    if (next.has(id)) next.delete(id);
    else next.add(id);
    return next;
  };
  const auditing = filter.judge_audit === "pending";
  const pendingAudit = agreement?.total.pending ?? 0;
  const total = summary?.total ?? 0;
  const selectedIds = [...selected];
  const busy = dialog !== null;
  const groupOf = (id: string) =>
    view === "groups" ? summary?.groups.find((g) => groupRows[g.key]?.rows.some((s) => s.id === id)) : undefined;
  const focused = focusId ? loaded.find((s) => s.id === focusId) : undefined;
  const filterCount = activeFilters(filter).length;

  const toggleGroup = (g: ReviewGroup) => {
    if (!open.has(g.key)) loadGroup(g);
    setOpen((cur) => toggle(cur, g.key));
  };
  const ruleGroup = (action: "accept" | "reject", g: ReviewGroup) =>
    g.filter &&
    startRuling(action, {
      label: t("knowledge.review.target.group", { group: groupLabel(g, t) }),
      selection: { filter: g.filter },
      confirm: true,
    });

  let right: ReactNode;
  if (detail?.kind === "selection" && selected.size > 0) {
    right = (
      <SelectionDetail
        rows={loaded.filter((s) => selected.has(s.id))}
        count={selectedIds.length}
        limit={RULING_CHUNK}
        busy={busy}
        onClear={() => setSelected(new Set())}
        onFocus={focusProposal}
        onAccept={() =>
          startRuling("accept", {
            label: t("knowledge.review.target.selected", { count: selectedIds.length }),
            selection: { ids: selectedIds },
            confirm: true,
          })
        }
        onReject={() =>
          startRuling("reject", {
            label: t("knowledge.review.target.selected", { count: selectedIds.length }),
            selection: { ids: selectedIds },
            confirm: true,
          })
        }
      />
    );
  } else if (detail?.kind === "group" && summary?.groups.some((g) => g.key === detail.key)) {
    const g = summary.groups.find((x) => x.key === detail.key)!;
    right = (
      <GroupDetail
        g={g}
        rows={groupRows[g.key]?.rows ?? []}
        busy={busy}
        onAccept={() => ruleGroup("accept", g)}
        onReject={() => ruleGroup("reject", g)}
        onSelectShown={() => setSelected((cur) => new Set([...cur, ...(groupRows[g.key]?.rows ?? []).map((s) => s.id)]))}
        onFocus={focusProposal}
      />
    );
  } else if (detail?.kind === "proposal" && focused) {
    const g = groupOf(focused.id);
    right = (
      <ProposalDetail
        ref={evidenceRef}
        s={focused}
        scope={scope}
        group={g}
        onSelectGroup={g ? () => setDetail({ kind: "group", key: g.key }) : undefined}
        onAccept={busy ? undefined : () => ruleOne("accept", focused, false)}
        onReject={busy ? undefined : () => ruleOne("reject", focused, false)}
        onEvidence={() => setEvidenceAsk((n) => n + 1)}
      />
    );
  } else {
    right = (
      <Overview auditing={auditing}>
        {agreement && <JudgeAgreement report={agreement} onAudit={() => applyFilter(auditFilter("pending"))} />}
        <RecentRulings
          rulings={rulings.rows}
          error={rulings.error}
          undoingId={undoingId}
          onUndo={(r) => void undoListed(r)}
          onMore={rulings.next ? () => void loadRulings(rulings.next) : undefined}
        />
      </Overview>
    );
  }

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <div className="console-segmented" role="group" aria-label={t("knowledge.review.scope.label")}>
          {(
            [
              ["tenant", t("knowledge.review.scope.tenant")],
              ["user", t("knowledge.review.scope.user")],
            ] as const
          ).map(([id, label]) => (
            <button
              key={id}
              type="button"
              aria-pressed={scope === id}
              className={scope === id ? "active" : undefined}
              onClick={() => setParam("scope", id === "user" ? "user" : undefined)}
            >
              {label}
            </button>
          ))}
        </div>
        <div className="console-segmented" role="group" aria-label={t("knowledge.review.view.label")}>
          {(["groups", "list"] as const).map((v) => (
            <button
              key={v}
              type="button"
              aria-pressed={view === v}
              className={view === v ? "active" : undefined}
              onClick={() => setParam("view", v === "list" ? "list" : undefined)}
            >
              {t(v === "list" ? "knowledge.review.view.list" : "knowledge.review.view.groups")}
            </button>
          ))}
        </div>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className={`console-btn${filtersOpen ? " active" : ""}`}
            aria-expanded={filtersOpen}
            aria-controls="review-filter-form"
            onClick={() => setFiltersOpen(!filtersOpen)}
            title={t("knowledge.review.toolbar.filtersTitle")}
          >
            {filterCount > 0
              ? t("knowledge.review.toolbar.filtersCount", { count: filterCount })
              : t("knowledge.review.toolbar.filters")}
          </button>
          <button
            type="button"
            className="console-btn console-icon-btn"
            aria-label={t("knowledge.review.toolbar.reload")}
            title={t("knowledge.review.toolbar.reload")}
            onClick={() => setReload((n) => n + 1)}
          >
            ↻
          </button>
          <CollapseButton label={t("knowledge.review.page.queue")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      {filtersOpen && (
        <div id="review-filter-form" className="review-filter-panel">
          <FilterForm filter={filter} onApply={applyFilter} />
        </div>
      )}
      <FilterChips filter={filter} onApply={applyFilter} />
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("knowledge.review.find.placeholder")}
          aria-label={t("knowledge.review.find.label")}
          value={quick}
          onChange={(e) => setQuick(e.target.value)}
        />
      </div>
      <div className="review-result">
        <span className="settings-muted" role="status">
          {summary ? t("knowledge.review.result.match", { count: total }) : t("knowledge.review.result.counting")}
        </span>
        <button
          type="button"
          className="console-btn"
          disabled={total === 0 || busy}
          onClick={() =>
            startRuling("accept", { label: t("knowledge.review.target.allMatching"), selection: { filter }, confirm: true })
          }
        >
          {t(auditing ? "knowledge.review.result.confirmAll" : "knowledge.review.result.acceptAll")}
        </button>
        <button
          type="button"
          className="danger"
          disabled={total === 0 || busy}
          onClick={() =>
            startRuling("reject", { label: t("knowledge.review.target.allMatching"), selection: { filter }, confirm: true })
          }
        >
          {t(auditing ? "knowledge.review.result.overturnAll" : "knowledge.review.result.rejectAll")}
        </button>
        {selected.size > 0 && (
          <button
            type="button"
            className="review-link"
            onClick={() => setDetail({ kind: "selection" })}
            aria-pressed={detail?.kind === "selection"}
          >
            {t("knowledge.review.result.selected", { count: selected.size })}
          </button>
        )}
      </div>
      {pendingAudit > 0 && !auditing && (
        <p className="review-audit-chip">
          <button type="button" className="review-link" onClick={() => applyFilter(auditFilter("pending"))}>
            {t("knowledge.review.result.auditChip", { count: pendingAudit })}
          </button>
        </p>
      )}
      <div className="console-tree-box">
        <ReviewTree
          view={view}
          groups={summary ? summary.groups : loadErr === undefined ? null : []}
          open={open}
          groupRows={groupRows}
          listRows={listRows}
          quick={quick}
          focusId={focusId}
          shownProposal={detail?.kind === "proposal" ? focusId : undefined}
          shownGroup={detail?.kind === "group" ? detail.key : undefined}
          checked={selected}
          onToggleGroup={toggleGroup}
          onSelectGroup={(g) => {
            setDetail({ kind: "group", key: g.key });
            if (!open.has(g.key)) toggleGroup(g);
          }}
          onMoreGroup={(g) => {
            const st = groupRows[g.key];
            if (!st?.next || !g.filter) return;
            void loadRows(g.filter, st.next).then((more) =>
              setGroupRows((cur) => ({
                ...cur,
                [g.key]: { ...more, rows: [...(cur[g.key]?.rows ?? []), ...more.rows] },
              })),
            );
          }}
          onMoreList={() =>
            void loadRows(filter, listRows.next).then((more) =>
              setListRows((cur) => ({ ...more, rows: [...cur.rows, ...more.rows] })),
            )
          }
          onFocus={focusProposal}
          onToggleCheck={(id) => {
            const next = toggle(selected, id);
            setSelected(next);
            if (next.size > 0) setDetail({ kind: "selection" });
          }}
        />
      </div>
    </div>
  );

  return (
    <div className="console-page review-page">
      <div className="console-title">
        <h2>{t("knowledge.review.page.title")}</h2>
        <span className="settings-muted">{t("knowledge.review.page.subtitle")}</span>
      </div>
      {scopeId && (
        <p className="review-warn console-notice">
          {t.rich("knowledge.review.page.reviewingUser", { subject: <code>{scopeId}</code> })}
        </p>
      )}
      {loadErr !== undefined && <div className="settings-error">{errText(loadErr)}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={420}
        minLeftWidth={300}
        minRightWidth={380}
        storageKey="loomcycle.split.review"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("knowledge.review.page.queue")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{right}</div>
      </Splitter>

      {dialog && (
        <RuleDialog
          state={dialog}
          onReason={(reason) => setDialog({ ...dialog, reason })}
          onStart={() => void execute(dialog)}
          onConfirm={(ok) => {
            if (ok) setDialog({ ...dialog, step: "ruling", progress: undefined });
            confirmRef.current?.(ok);
          }}
          onCancel={() => {
            confirmRef.current?.(false);
            setDialog(null);
          }}
        />
      )}
      {toast && <UndoToast toast={toast} onUndo={() => void undo()} onClose={() => setToast(null)} />}
    </div>
  );
}
