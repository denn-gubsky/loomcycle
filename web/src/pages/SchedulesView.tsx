import { useCallback, useEffect, useMemo, useState } from "react";
import { getScheduleState, listSchedules, type ScheduleListEntry, type ScheduleStateView } from "../api";
import Splitter from "../components/Splitter";
import ScheduleDetailPane from "../components/ScheduleDetailPane";
import ScheduleForkForm from "../components/ScheduleForkForm";
import ScheduleCreateForm from "../components/ScheduleCreateForm";
import { CollapseButton, DetailHeader, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import {
  matchesName,
  nextFire,
  passesSwitch,
  sectionOf,
  stateMark,
  type ScheduleSection,
  type SourceSwitch,
} from "./schedules/rows";
import { rowMessages, useAgentsT, type AgentsT } from "../i18n/agents";

// The Schedules page (/schedules, RFC E): the scheduled-run definitions as the
// two-pane console of the Documents, Memory, Ontology and Review pages — the
// schedules on the left in two sections (the ones the runtime holds, and the yaml
// templates waiting to be forked), the selected one on the right with its actions in
// the header.
//
// The list and every schedule's run state are read every 15 s, so each row carries
// its state (a dot) and when it fires next; the detail pane reads its own schedule's
// state faster.

const REFRESH_MS = 15_000;

const SECTIONS = (t: AgentsT): { id: ScheduleSection; label: string; empty: string }[] => [
  { id: "schedules", label: t("agents.schedules.section.schedules"), empty: t("agents.schedules.emptySchedules") },
  { id: "templates", label: t("agents.schedules.section.templates"), empty: t("agents.schedules.emptyTemplates") },
];

export default function SchedulesView() {
  const t = useAgentsT();
  const [entries, setEntries] = useState<ScheduleListEntry[]>([]);
  const [states, setStates] = useState<Record<string, ScheduleStateView>>({});
  const [loaded, setLoaded] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [selectedName, setSelectedName] = useState<string>("");
  const [refreshKey, setRefreshKey] = useState(0);
  const refreshNow = useCallback(() => setRefreshKey((k) => k + 1), []);
  const [now, setNow] = useState(() => Date.now());

  const [filterText, setFilterText] = useState("");
  const [source, setSource] = useState<SourceSwitch>("all");
  const [closed, setClosed] = useState<ReadonlySet<ScheduleSection>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.schedules.collapsed.tree");

  const [forkModalTemplate, setForkModalTemplate] = useState<string | null>(null);
  const [createOpen, setCreateOpen] = useState(false);

  useEffect(() => {
    let cancelled = false;
    const fetchAll = async () => {
      try {
        const resp = await listSchedules();
        if (cancelled) return;
        const list = resp.entries ?? [];
        setEntries(list);
        setErr(null);
        setLoaded(true);
        setSelectedName((cur) => cur || list.find((e) => e.in_substrate)?.name || list[0]?.name || "");
        // Each held schedule's state, for its row. A state not seeded yet (404) or
        // unreadable leaves the row without a dot.
        const pairs = await Promise.all(
          list
            .filter((e) => e.active_def_id)
            .map((e) =>
              getScheduleState(e.active_def_id!)
                .then((s) => [e.name, s] as const)
                .catch(() => null),
            ),
        );
        if (cancelled) return;
        const next: Record<string, ScheduleStateView> = {};
        for (const p of pairs) if (p) next[p[0]] = p[1];
        setStates(next);
        setNow(Date.now());
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      }
    };
    void fetchAll();
    const t = setInterval(fetchAll, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [refreshKey]);

  const shown = useMemo(
    () => entries.filter((e) => passesSwitch(e, source) && matchesName(e, filterText)),
    [entries, source, filterText],
  );
  const counts = useMemo(() => {
    const c = { all: entries.length, dynamic: 0, static: 0 };
    for (const e of entries) {
      if (e.in_substrate) c.dynamic++;
      if (e.in_static) c.static++;
    }
    return c;
  }, [entries]);

  const selectedEntry = entries.find((e) => e.name === selectedName);
  const toggle = (id: ScheduleSection) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <div className="console-segmented" role="group" aria-label={t("agents.schedules.sourceAria")}>
          {(["all", "dynamic", "static"] as const).map((s) => (
            <button
              key={s}
              type="button"
              className={source === s ? "active" : undefined}
              aria-pressed={source === s}
              onClick={() => setSource(s)}
              title={t(`agents.schedules.sourceTitle.${s}`)}
            >
              {t("agents.schedules.sourceCount", { source: t(`agents.schedules.source.${s}`), count: counts[s] })}
            </button>
          ))}
        </div>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={refreshNow}
            title={t("agents.schedules.reload")}
            aria-label={t("agents.schedules.reload")}
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setCreateOpen(true)}
            title={t("agents.schedules.newTitle")}
          >
            {t("agents.schedules.new")}
          </button>
          <CollapseButton label={t("agents.schedules.listLabel")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("agents.schedules.filterPlaceholder")}
          aria-label={t("agents.schedules.filterAria")}
          value={filterText}
          onChange={(e) => setFilterText(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("agents.schedules.treeAria")} onKeyDown={treeKeyDown}>
          {SECTIONS(t).map((sec) => {
            const rows = shown.filter((e) => sectionOf(e) === sec.id);
            // The templates section only appears when there is a template to show.
            if (sec.id === "templates" && rows.length === 0) return null;
            const open = !closed.has(sec.id);
            return (
              <TreeItem
                key={sec.id}
                depth={0}
                className="onto-section"
                expandable
                expanded={open}
                onToggle={() => toggle(sec.id)}
                selected={false}
                onSelect={() => toggle(sec.id)}
                tabbable={!selectedEntry && sec.id === "schedules"}
                name={sec.label}
                count={
                  <span className="etree-count" aria-label={t("agents.schedules.countAria", { count: rows.length })}>
                    {rows.length}
                  </span>
                }
              >
                {rows.length > 0
                  ? rows.map((e) => <ScheduleRow key={e.name} e={e} st={states[e.name]} now={now} selected={e.name === selectedName} onSelect={() => setSelectedName(e.name)} />)
                  : [
                      <li key="none" role="none" className="console-tree-note">
                        {filterText.trim() || source !== "all"
                          ? t("agents.schedules.noMatch")
                          : loaded
                            ? sec.empty
                            : t("agents.schedules.loading")}
                      </li>,
                    ]}
              </TreeItem>
            );
          })}
        </ul>
      </div>
    </div>
  );

  const detail = selectedEntry ? (
    <ScheduleDetailPane
      key={selectedEntry.name}
      entry={selectedEntry}
      onMutated={refreshNow}
      onForkTemplate={() => setForkModalTemplate(selectedEntry.name)}
    />
  ) : (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("agents.schedules.crumb") }]} />
      <div className="console-detail-body">
        <p className="settings-help">
          {loaded && entries.length === 0
            ? t("agents.schedules.none")
            : t("agents.schedules.select")}
        </p>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("agents.schedules.title")}</h2>
      </div>
      {err && <div className="settings-error">{t("agents.schedules.error", { error: err })}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={380}
        storageKey="loomcycle.split.schedules"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("agents.schedules.listLabel")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
      {forkModalTemplate && (
        <ScheduleForkForm
          templateName={forkModalTemplate}
          onClose={() => setForkModalTemplate(null)}
          onForked={() => {
            setForkModalTemplate(null);
            refreshNow();
          }}
        />
      )}
      {createOpen && (
        <ScheduleCreateForm
          existingNames={entries.map((e) => e.name)}
          onClose={() => setCreateOpen(false)}
          onCreated={() => {
            setCreateOpen(false);
            refreshNow();
          }}
        />
      )}
    </div>
  );
}

// ScheduleRow is one schedule on one line: its state dot, name, marks (yaml too,
// owner token retired) and, on the right, when it fires next.
function ScheduleRow({
  e,
  st,
  now,
  selected,
  onSelect,
}: {
  e: ScheduleListEntry;
  st?: ScheduleStateView;
  now: number;
  selected: boolean;
  onSelect: () => void;
}) {
  const t = useAgentsT();
  const rm = rowMessages(t);
  const mark = e.in_substrate ? stateMark(st, now, rm) : undefined;
  const fire = e.in_substrate ? nextFire(st, now, rm) : "";
  const marks: { key: string; text: string; warn?: boolean }[] = [];
  if (e.source === "both") marks.push({ key: "yaml", text: t("agents.schedules.mark.yaml") });
  if (e.acl_owner?.token_retired) marks.push({ key: "owner", text: t("agents.schedules.mark.ownerRetired"), warn: true });
  return (
    <TreeItem
      depth={1}
      expandable={false}
      expanded={false}
      onToggle={() => {}}
      selected={selected}
      onSelect={onSelect}
      tabbable={selected}
      icon={mark && <span className={`sched-dot sched-dot-${mark.kind}`} role="img" aria-label={mark.label} title={mark.label} />}
      name={e.name}
      title={[
        e.name,
        e.latest_version ? `v${e.latest_version}` : "",
        mark?.label ?? t("agents.schedules.yamlTemplate"),
        st?.next_run_at ? t("agents.schedules.next", { time: st.next_run_at }) : "",
      ]
        .filter(Boolean)
        .join(" — ")}
      marks={
        marks.length > 0 ? (
          <span className="etree-marks">
            {marks.map((m) => (
              <span key={m.key} className={`console-mark${m.warn ? " console-mark-warn" : ""}`}>
                {m.text}
              </span>
            ))}
          </span>
        ) : undefined
      }
      count={
        fire ? (
          <span className="etree-count" title={st?.next_run_at}>
            {fire}
          </span>
        ) : undefined
      }
    />
  );
}

// SourceChip renders the static/dynamic/both badge (the detail header and the
// Volumes page draw it too).
export function SourceChip({ source }: { source: ScheduleListEntry["source"] }) {
  const t = useAgentsT();
  const label =
    source === "static-only"
      ? t("agents.schedules.source.static")
      : source === "dynamic-only"
        ? t("agents.schedules.source.dynamic")
        : t("agents.schedules.source.both");
  return <span className={`source-chip source-chip-${source}`}>{label}</span>;
}
