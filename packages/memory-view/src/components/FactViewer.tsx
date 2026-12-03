import { useEffect, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import { useMvT } from "../i18n/text";
import type { FactRow, MemoryScope } from "../types";
import { useMemoryData } from "../lib/dataLayer";
import Splitter from "./Splitter";
import ChunkDetailPanel from "./ChunkDetailPanel";
import CoverageBar from "./CoverageBar";
import RememberBox from "./RememberBox";
import ActionMenu, { type ActionMenuItem } from "./ActionMenu";
import { CollapseButton, DetailHeader, MvIcon, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "./Pane";
import { factVerdict } from "../lib/factVerdict";

// FactViewer — a browse LIST + a detail panel over a scope's entity-tier FACTS
// (RFC BL P4c / RFC BV), in the same two-pane shell as the Entries tab: the
// left pane's toolbar holds the filters and the occasional actions (remember a
// fact, run a consolidation pass), so the list starts at the top of the page.
// Deliberately minimal per RFC BV: the supersession chain + relations are a
// LIST (see ChunkDetailPanel), not a graph canvas — rich graph/timeline views
// belong to loomboard, which composes this same package.
//
// The list is metadata-only (list_facts returns no bodies); clicking a row
// fetches the body + entity block via get_chunk, exactly as the backend intends.
export interface FactViewerProps {
  /** Which scope's facts to browse. Default "user" (the entity tier's default). */
  scope?: MemoryScope;
  /** Browse-by-subject override (?scope_id=) — point the viewer at a subject. */
  scopeId?: string;
  /** Host-supplied "run a consolidation pass" affordance; absent hides it. */
  onRunConsolidation?: (scopeId: string) => void;
}

type ClassFilter = "" | "derived" | "evidential";

const CLASSES = [
  { value: "", label: "facts.class.all", title: "facts.class.allTitle" },
  { value: "derived", label: "facts.class.derived", title: "facts.class.derivedTitle" },
  { value: "evidential", label: "facts.class.evidential", title: "facts.class.evidentialTitle" },
] as const satisfies readonly { value: ClassFilter; label: string; title: string }[];

export default function FactViewer({ scope = "user", scopeId, onRunConsolidation }: FactViewerProps) {
  const data = useMemoryData();
  const t = useMvT();
  const fmt = useFormat();
  const [facts, setFacts] = useState<FactRow[]>([]);
  const [truncated, setTruncated] = useState(false);
  const [selectedId, setSelectedId] = useState<string>("");
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [listHidden, setListHidden] = usePersistedFlag("loomcycle.memory.collapsed.facts");
  const [rememberOpen, setRememberOpen] = useState(false);

  // Filters. The type box is a SERVER-SIDE exact match (the backend filters
  // `c.type = ?`), debounced so a partial-word keystroke doesn't spam the store.
  const [typeInput, setTypeInput] = useState("");
  const [typeFilter, setTypeFilter] = useState("");
  const [classFilter, setClassFilter] = useState<ClassFilter>("");
  const [includeRetired, setIncludeRetired] = useState(false);
  // Refused facts are hidden by default, exactly as they are from an agent's recall.
  // The toggle is how an operator reads what was refused AND why — which is the whole
  // reason a refusal withholds rather than deletes.
  const [includeRefuted, setIncludeRefuted] = useState(false);
  // Bumped after a verdict or a new fact, to re-run the list: withholding a fact removes
  // it from the default view, and a stale row would still offer to withhold it again.
  const [reloadKey, setReloadKey] = useState(0);
  const reload = () => setReloadKey((n) => n + 1);

  useEffect(() => {
    const t = setTimeout(() => setTypeFilter(typeInput.trim()), 300);
    return () => clearTimeout(t);
  }, [typeInput]);

  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    data
      .listFacts(scope, {
        type: typeFilter || undefined,
        class: classFilter || undefined,
        includeRetired,
        includeRefuted,
        scopeId,
      })
      .then((resp) => {
        if (cancelled) return;
        setFacts(resp.facts ?? []);
        setTruncated(resp.truncated);
        setErr(null);
      })
      .catch((e) => {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [data, scope, scopeId, typeFilter, classFilter, includeRetired, includeRefuted, reloadKey]);

  const addItems: ActionMenuItem[] = [
    {
      key: "remember",
      label: t("facts.remember"),
      title: t("facts.rememberTitle"),
      run: () => setRememberOpen(true),
    },
  ];
  if (onRunConsolidation) {
    addItems.push({
      key: "consolidate",
      label: t("facts.consolidate"),
      // Staging, not starting: the host previews the pass before anything spends tokens.
      title: t("facts.consolidateTitle"),
      run: () => onRunConsolidation(scopeId ?? ""),
    });
  }

  const selectedFact = facts.find((f) => f.id === selectedId);

  const list = (
    <div className="mv-pane">
      <div className="mv-toolbar">
        <div className="mv-segmented" role="group" aria-label={t("facts.classGroup")}>
          {CLASSES.map((c) => (
            <button
              key={c.value || "all"}
              type="button"
              aria-pressed={classFilter === c.value}
              className={classFilter === c.value ? "active" : undefined}
              onClick={() => setClassFilter(c.value)}
              title={t(c.title)}
            >
              {t(c.label)}
            </button>
          ))}
        </div>
        <div className="mv-segmented mv-toggles" role="group" aria-label={t("facts.includeGroup")}>
          <button
            type="button"
            aria-pressed={includeRetired}
            className={includeRetired ? "active" : undefined}
            onClick={() => setIncludeRetired(!includeRetired)}
            title={t("facts.includeRetiredTitle")}
            aria-label={t("facts.includeRetiredLabel")}
          >
            {t("facts.includeRetired")}
          </button>
          <button
            type="button"
            aria-pressed={includeRefuted}
            className={includeRefuted ? "active" : undefined}
            onClick={() => setIncludeRefuted(!includeRefuted)}
            title={t("facts.includeRefusedTitle")}
            aria-label={t("facts.includeRefusedLabel")}
          >
            {t("facts.includeRefused")}
          </button>
        </div>
        <div className="mv-toolbar-actions">
          <ActionMenu label={t("facts.add")} items={addItems} />
          <button
            type="button"
            className="mv-icon-btn"
            onClick={reload}
            title={t("common.reload")}
            aria-label={t("common.reload")}
          >
            <MvIcon kind="reload" />
          </button>
          <CollapseButton label={t("facts.collapse")} onClick={() => setListHidden(true)} />
        </div>
      </div>
      <div className="mv-find" role="search">
        <input
          type="search"
          className="mv-find-input"
          placeholder={t("facts.typePlaceholder")}
          aria-label={t("facts.typeLabel")}
          value={typeInput}
          onChange={(e) => setTypeInput(e.target.value)}
        />
      </div>
      {rememberOpen && (
        <div className="mv-inline-panel">
          <RememberBox scope={scope} scopeId={scopeId} onRemembered={reload} />
          <button
            type="button"
            className="mv-icon-btn"
            onClick={() => setRememberOpen(false)}
            aria-label={t("facts.closeRemember")}
            title={t("common.close")}
          >
            <MvIcon kind="close" />
          </button>
        </div>
      )}
      <CoverageBar scope={scope} scopeId={scopeId} reloadKey={reloadKey} />
      <div className="mv-tree-box">
        {facts.length === 0 ? (
          <div className="mv-tree-empty">{loading ? t("common.loading") : t("facts.none")}</div>
        ) : (
          <ul className="etree" role="tree" aria-label={t("facts.tree")} onKeyDown={treeKeyDown}>
            {facts.map((f, i) => (
              <TreeItem
                key={f.id}
                depth={0}
                expandable={false}
                expanded={false}
                onToggle={() => {}}
                selected={f.id === selectedId}
                onSelect={() => setSelectedId(f.id)}
                tabbable={f.id === selectedId || (!selectedId && i === 0)}
                icon={<MvIcon kind="fact" />}
                name={f.title || f.id}
                title={f.title || f.id}
                marks={<FactMarks fact={f} />}
              />
            ))}
            {truncated && (
              <li role="none" className="mv-tree-note">
                {t("facts.truncated")}
              </li>
            )}
          </ul>
        )}
      </div>
    </div>
  );

  const detail = (
    <div className="mv-pane">
      {!selectedId && <div className="mv-empty">{t("facts.pick")}</div>}
      {selectedId && (
        <div className="mv-detail">
          <DetailHeader
            crumbs={[
              { label: scope, title: t("common.scopeTitle", { scope }) },
              ...(scopeId ? [{ label: scopeId }] : []),
              { label: t("facts.crumb") },
              { label: selectedFact?.title || selectedId, title: selectedId },
            ]}
          />
          <ChunkDetailPanel
            scope={scope}
            scopeId={scopeId}
            chunkId={selectedId}
            onNavigate={setSelectedId}
            onVerdictRecorded={reload}
          />
        </div>
      )}
    </div>
  );

  return (
    <div className="mv-console">
      {err && <div className="err memory-err">{err}</div>}
      <Splitter
        className="mv-split"
        defaultLeftWidth={380}
        minLeftWidth={260}
        minRightWidth={360}
        storageKey="loomcycle.split.facts"
        hideLeft={listHidden}
        onHandleDoubleClick={() => setListHidden(true)}
        leftRail={
          <PaneRail
            label={t("facts.show")}
            count={`${fmt.number(facts.length)}${truncated ? "+" : ""}`}
            countLabel={t(truncated ? "facts.railCountFloor" : "facts.railCount", { count: facts.length })}
            onExpand={() => setListHidden(false)}
          />
        }
      >
        {list}
        {detail}
      </Splitter>
    </div>
  );
}

// FactMarks are a fact row's badges at its right edge: type, class, retired, refused.
function FactMarks({ fact: f }: { fact: FactRow }) {
  const t = useMvT();
  return (
    <span className="etree-marks">
      {f.type && (
        <span className="fact-type-badge" title={t("facts.typeTitle", { type: f.type })}>
          {f.type}
        </span>
      )}
      {f.entity.class === "evidential" && (
        <span className="fact-class-badge fact-class-source" title={t("facts.sourceTitle")}>
          {t("badge.source")}
        </span>
      )}
      {f.entity.retired && <span className="fact-retired-badge">{t("badge.retired")}</span>}
      {factVerdict(f.entity).state === "withheld" && (
        <span className="fact-verdict-badge fact-verdict-withheld" title={t("facts.refusedTitle")}>
          {t("badge.refused")}
        </span>
      )}
    </span>
  );
}
