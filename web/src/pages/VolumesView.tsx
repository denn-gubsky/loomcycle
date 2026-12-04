import { useCallback, useEffect, useMemo, useState } from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import {
  type EphemeralVolumeEntry,
  type LibraryEntry,
  type PersistentVolumeEntry,
  type VolumeDefRow,
  deleteVolume,
  listEphemeralVolumes,
  listLibraryAgents,
  listVolumes,
  purgeVolume,
} from "../api";
import Splitter from "../components/Splitter";
import VolumeEditModal from "../components/VolumeEditModal";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import {
  SECTIONS,
  boundBy as invertBindings,
  deriveBindings,
  liftRefusal,
  matchesName,
  toItems,
  type VolumeItem,
  type VolumeSection,
} from "./volumes/model";
import { useKnowledgeT, type KnowledgeT } from "../i18n/knowledge";

// VolumesView (/volumes, RFC AH) — the filesystem volumes as the two-pane console
// of the other pages: the static (operator yaml), dynamic (this tenant's) and
// ephemeral (live, run-scoped) volumes as sections of one list on the left, the
// selected volume on the right with Delete and Purge in its header when it is the
// tenant's own. A VolumeDef is flat — no versions, promote or retire — so the
// detail is the volume itself and which agents bind it. Tenant scoping is
// server-side (the authoritative principal); the page never assumes it sees
// another tenant's volumes. /volumes/persistent and /volumes/ephemeral, the old
// tab addresses, open on the dynamic and ephemeral sections.

const REFRESH_MS = 10_000;

type Selection = { section: VolumeSection; key?: string } | null;

// The section's label and its one-line description, in the page's language.
function sectionLabel(t: KnowledgeT, id: VolumeSection): string {
  return t(`knowledge.volumes.section.${id}.label`);
}
function sectionAbout(t: KnowledgeT, id: VolumeSection): string {
  return t(`knowledge.volumes.section.${id}.about`);
}

function sectionFromPath(pathname: string): VolumeSection | undefined {
  if (/\/volumes\/ephemeral/.test(pathname)) return "ephemeral";
  if (/\/volumes\/persistent/.test(pathname)) return "dynamic";
  return undefined;
}

export default function VolumesView() {
  const t = useKnowledgeT();
  const loc = useLocation();
  const navigate = useNavigate();
  const [persistent, setPersistent] = useState<PersistentVolumeEntry[]>([]);
  const [ephemeral, setEphemeral] = useState<EphemeralVolumeEntry[]>([]);
  // agentName -> volume names it binds (for "bound by").
  const [bindings, setBindings] = useState<Record<string, string[]>>({});
  const [loaded, setLoaded] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [actionErr, setActionErr] = useState<string | null>(null);
  const [refreshKey, setRefreshKey] = useState(0);
  const refreshNow = useCallback(() => setRefreshKey((k) => k + 1), []);
  const [filter, setFilter] = useState("");
  const [closed, setClosed] = useState<ReadonlySet<VolumeSection>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.volumes.collapsed.tree");
  const [selection, setSelection] = useState<Selection>(() => {
    const s = sectionFromPath(loc.pathname);
    return s ? { section: s } : null;
  });

  const [showCreate, setShowCreate] = useState(false);
  const [purgeTarget, setPurgeTarget] = useState<PersistentVolumeEntry | null>(null);

  useEffect(() => {
    let cancelled = false;
    const fetchAll = async () => {
      try {
        const [pv, ev, agents] = await Promise.all([
          listVolumes(),
          listEphemeralVolumes(),
          // Bindings are best-effort: an agent-list failure shouldn't blank the
          // volumes, so it's tolerated (bindings stay empty).
          listLibraryAgents().catch(() => ({ entries: [] as LibraryEntry[] })),
        ]);
        if (cancelled) return;
        setPersistent(pv.entries ?? []);
        setEphemeral(ev.entries ?? []);
        setBindings(deriveBindings(agents.entries ?? []));
        setErr(null);
        setLoaded(true);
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

  const items = useMemo(() => toItems(persistent, ephemeral), [persistent, ephemeral]);
  const bound = useMemo(() => invertBindings(bindings), [bindings]);
  const selected = selection?.key ? items.find((i) => i.key === selection.key) : undefined;
  const filtering = filter.trim() !== "";

  const select = (s: Selection) => {
    setSelection(s);
    // The bare /volumes is the page's address now; the old tab addresses only open it.
    if (loc.pathname !== "/volumes") navigate("/volumes", { replace: true });
  };

  const toggle = (id: VolumeSection) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  const handleDelete = async (row: PersistentVolumeEntry) => {
    if (
      !window.confirm(t("knowledge.volumes.deleteConfirm", { name: row.name }))
    ) {
      return;
    }
    setActionErr(null);
    try {
      await deleteVolume(row.name);
      setSelection({ section: "dynamic" });
      refreshNow();
    } catch (e) {
      setActionErr(t("knowledge.volumes.deleteFailed", { error: liftRefusal(e) }));
    }
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {t("knowledge.volumes.count", { count: items.length })}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={refreshNow}
            title={t("knowledge.volumes.reload")}
            aria-label={t("knowledge.volumes.reload")}
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setShowCreate(true)}
            title={t("knowledge.volumes.newTitle")}
          >
            {t("knowledge.volumes.new")}
          </button>
          <CollapseButton label={t("knowledge.volumes.listLabel")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("knowledge.volumes.filterPlaceholder")}
          aria-label={t("knowledge.volumes.filterLabel")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("knowledge.volumes.treeLabel")} onKeyDown={treeKeyDown}>
          {SECTIONS.map((sec) => {
            const all = items.filter((i) => i.section === sec.id);
            const rows = all.filter((i) => matchesName(i, filter));
            if (filtering && rows.length === 0) return null;
            const sectionSelected = selection?.section === sec.id && !selection.key;
            return (
              <TreeItem
                key={sec.id}
                depth={0}
                className={`onto-section${all.length === 0 ? " console-section-empty" : ""}`}
                expandable={all.length > 0}
                expanded={filtering || !closed.has(sec.id)}
                onToggle={() => toggle(sec.id)}
                selected={sectionSelected}
                onSelect={() => select({ section: sec.id })}
                tabbable={sectionSelected || (!selection && sec.id === "static")}
                name={sectionLabel(t, sec.id)}
                title={sectionAbout(t, sec.id)}
                count={
                  <span
                    className="etree-count"
                    aria-label={t("knowledge.volumes.sectionCount", { count: all.length, section: sectionLabel(t, sec.id) })}
                  >
                    {all.length}
                  </span>
                }
              >
                {rows.map((it) => (
                  <VolumeRow
                    key={it.key}
                    it={it}
                    agents={bound[it.name]?.length ?? 0}
                    selected={selection?.key === it.key}
                    onSelect={() => select({ section: it.section, key: it.key })}
                  />
                ))}
              </TreeItem>
            );
          })}
        </ul>
        {filtering && !items.some((i) => matchesName(i, filter)) && (
          <p className="console-tree-note" role="status">
            {t("knowledge.volumes.noMatch")}
          </p>
        )}
      </div>
    </div>
  );

  let detail;
  if (selected) {
    detail = (
      <VolumeDetail
        it={selected}
        agents={bound[selected.name] ?? []}
        onSelectSection={() => select({ section: selected.section })}
        onDelete={selected.section === "dynamic" ? () => void handleDelete(selected.v as PersistentVolumeEntry) : undefined}
        onPurge={selected.section === "dynamic" ? () => setPurgeTarget(selected.v as PersistentVolumeEntry) : undefined}
      />
    );
  } else {
    const sec = SECTIONS.find((s) => s.id === selection?.section);
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={
            sec
              ? [{ label: t("knowledge.volumes.title"), onClick: () => select(null) }, { label: sectionLabel(t, sec.id) }]
              : [{ label: t("knowledge.volumes.title") }]
          }
          actions={
            (!sec || sec.id === "dynamic") && (
              <button type="button" className="console-primary" onClick={() => setShowCreate(true)}>
                {t("knowledge.volumes.newVolume")}
              </button>
            )
          }
        />
        <div className="console-detail-body">
          {(sec ? [sec] : SECTIONS).map((s) => (
            <p className="settings-help" key={s.id}>
              {!sec && <strong>{t("knowledge.volumes.sectionLead", { section: sectionLabel(t, s.id) })}</strong>}
              {sectionAbout(t, s.id)}
            </p>
          ))}
          <p className="settings-help">{t("knowledge.volumes.boundByHelp")}</p>
          {loaded && sec && items.every((i) => i.section !== sec.id) && (
            <p className="settings-help">
              {sec.id === "ephemeral"
                ? t("knowledge.volumes.empty.ephemeral")
                : sec.id === "static"
                  ? t("knowledge.volumes.empty.static")
                  : t("knowledge.volumes.empty.dynamic")}
            </p>
          )}
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("knowledge.volumes.title")}</h2>
      </div>
      {err && <div className="settings-error">{t("knowledge.volumes.loadFailed", { error: err })}</div>}
      {actionErr && <div className="settings-error">{actionErr}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={380}
        storageKey="loomcycle.split.volumes"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("knowledge.volumes.listLabel")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>

      {showCreate && (
        <VolumeEditModal
          existingNames={persistent.map((p) => p.name)}
          onClose={() => setShowCreate(false)}
          onSaved={() => {
            setShowCreate(false);
            refreshNow();
          }}
        />
      )}
      {purgeTarget && (
        <PurgeConfirmModal
          volume={purgeTarget}
          onClose={() => setPurgeTarget(null)}
          onPurged={() => {
            setPurgeTarget(null);
            setSelection({ section: "dynamic" });
            refreshNow();
          }}
          onError={(m) => {
            setPurgeTarget(null);
            setActionErr(t("knowledge.volumes.purgeFailed", { error: m }));
          }}
        />
      )}
    </div>
  );
}

// VolumeRow is one volume on one line: its marks (mode, default, dynamic root,
// the run of an ephemeral one) and, on the right, how many agents bind it.
function VolumeRow({
  it,
  agents,
  selected,
  onSelect,
}: {
  it: VolumeItem;
  agents: number;
  selected: boolean;
  onSelect: () => void;
}) {
  const t = useKnowledgeT();
  const marks: string[] = [String(it.v.mode)];
  if (it.section !== "ephemeral") {
    if (it.v.default) marks.push(t("knowledge.volumes.mark.default"));
    if (it.v.dynamic_root) marks.push(t("knowledge.volumes.mark.dynamicRoot"));
  } else {
    marks.push(t("knowledge.volumes.mark.run", { run: it.v.root_run_id.slice(0, 12) }));
  }
  return (
    <TreeItem
      depth={1}
      expandable={false}
      expanded={false}
      onToggle={() => {}}
      selected={selected}
      onSelect={onSelect}
      tabbable={selected}
      name={it.name}
      title={[it.name, it.v.path, agents > 0 ? t("knowledge.volumes.boundByAgents", { count: agents }) : ""].filter(Boolean).join(" — ")}
      marks={
        <span className="etree-marks">
          {marks.map((m) => (
            <span key={m} className="console-mark">
              {m}
            </span>
          ))}
        </span>
      }
      count={
        agents > 0 ? (
          <span className="etree-count" aria-label={t("knowledge.volumes.boundByAgentsLabel", { count: agents })}>
            {agents}
          </span>
        ) : undefined
      }
    />
  );
}

function VolumeDetail({
  it,
  agents,
  onSelectSection,
  onDelete,
  onPurge,
}: {
  it: VolumeItem;
  agents: string[];
  onSelectSection: () => void;
  onDelete?: () => void;
  onPurge?: () => void;
}) {
  const t = useKnowledgeT();
  const v = it.v;
  const pv = it.section !== "ephemeral" ? it.v : undefined;
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: sectionLabel(t, it.section), onClick: onSelectSection }, { label: it.name }]}
        actions={
          (onDelete || onPurge) && (
            <>
              {onDelete && (
                <button type="button" onClick={onDelete} title={t("knowledge.volumes.deleteTitle")}>
                  {t("knowledge.volumes.delete")}
                </button>
              )}
              {onPurge && (
                <button
                  type="button"
                  className="danger"
                  onClick={onPurge}
                  title={t("knowledge.volumes.purgeTitle")}
                >
                  {t("knowledge.volumes.purgeAction")}
                </button>
              )}
            </>
          )
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("knowledge.volumes.field.source"), sectionLabel(t, it.section)],
            [t("knowledge.volumes.field.path"), v.path ? <code key="p">{v.path}</code> : "—"],
            [t("knowledge.volumes.field.mode"), <code key="m">{String(v.mode)}</code>],
            [t("knowledge.volumes.field.default"), pv?.default ? t("knowledge.volumes.yes") : null],
            [t("knowledge.volumes.field.dynamicRoot"), pv?.dynamic_root ? t("knowledge.volumes.dynamicRootYes") : null],
            [
              t("knowledge.volumes.field.run"),
              it.section === "ephemeral" ? (
                <Link key="r" to={`/agents?run=${encodeURIComponent(it.v.root_run_id)}`}>
                  <code>{it.v.root_run_id}</code>
                </Link>
              ) : null,
            ],
            [t("knowledge.volumes.field.created"), v.created_at ? <time dateTime={v.created_at}>{v.created_at}</time> : null],
          ]}
        />
        {it.section !== "ephemeral" && (
          <>
            <div className="console-section-label">{t("knowledge.volumes.boundBy")}</div>
            {agents.length > 0 ? (
              <div className="etree-marks volumes-agents">
                {agents.map((a) => (
                  <span key={a} className="console-mark">
                    {a}
                  </span>
                ))}
              </div>
            ) : (
              <p className="settings-help">{t("knowledge.volumes.noBinding")}</p>
            )}
            <p className="settings-help">
              {onPurge ? t("knowledge.volumes.staticOnlyPurge") : t("knowledge.volumes.staticOnly")}
            </p>
          </>
        )}
        <p className="settings-help">{sectionAbout(t, it.section)}</p>
      </div>
    </div>
  );
}

// ---- Purge confirm (type-to-confirm — the dangerous one) ----

function PurgeConfirmModal({
  volume,
  onClose,
  onPurged,
  onError,
}: {
  volume: PersistentVolumeEntry;
  onClose: () => void;
  onPurged: (row: VolumeDefRow) => void;
  onError: (msg: string) => void;
}) {
  const t = useKnowledgeT();
  const [typed, setTyped] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const confirmed = typed === volume.name;

  const submit = async () => {
    if (!confirmed) return;
    setSubmitting(true);
    try {
      const row = await purgeVolume(volume.name);
      onPurged(row);
    } catch (e) {
      onError(liftRefusal(e));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal library-modal" onClick={(e) => e.stopPropagation()}>
        <h3>{t("knowledge.volumes.purge.title", { name: volume.name })}</h3>
        <div className="warning-banner">
          {t.rich("knowledge.volumes.purge.warning", {
            destructive: <strong>{t("knowledge.volumes.purge.destructive")}</strong>,
            path: volume.path ? (
              <>
                {" "}
                (<code className="mono">{volume.path}</code>)
              </>
            ) : (
              ""
            ),
            stillUsed: <strong>{t("knowledge.volumes.purge.stillUsed")}</strong>,
          })}
        </div>
        <div className="library-modal-fields">
          <label className="library-modal-field">
            <span>{t.rich("knowledge.volumes.purge.typeName", { name: <code className="mono">{volume.name}</code> })}</span>
            <input
              type="text"
              value={typed}
              onChange={(e) => setTyped(e.target.value)}
              placeholder={volume.name}
              autoFocus
              autoComplete="off"
            />
          </label>
        </div>
        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>
            {t("knowledge.volumes.purge.cancel")}
          </button>
          <button
            type="button"
            className="danger"
            onClick={submit}
            disabled={!confirmed || submitting}
          >
            {submitting ? t("knowledge.volumes.purge.submitting") : t("knowledge.volumes.purge.submit")}
          </button>
        </div>
      </div>
    </div>
  );
}

