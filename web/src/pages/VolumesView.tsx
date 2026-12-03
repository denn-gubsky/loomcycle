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

function sectionFromPath(pathname: string): VolumeSection | undefined {
  if (/\/volumes\/ephemeral/.test(pathname)) return "ephemeral";
  if (/\/volumes\/persistent/.test(pathname)) return "dynamic";
  return undefined;
}

export default function VolumesView() {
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
      !window.confirm(
        `Delete (unmap) volume "${row.name}"? This removes the mapping but LEAVES the files on disk. Use Purge to also delete the directory tree.`,
      )
    ) {
      return;
    }
    setActionErr(null);
    try {
      await deleteVolume(row.name);
      setSelection({ section: "dynamic" });
      refreshNow();
    } catch (e) {
      setActionErr(`Delete failed: ${liftRefusal(e)}`);
    }
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {items.length.toLocaleString("en-US")} volume{items.length === 1 ? "" : "s"}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={refreshNow}
            title="Reload the volumes"
            aria-label="Reload the volumes"
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setShowCreate(true)}
            title="Create a dynamic volume for this tenant"
          >
            + New
          </button>
          <CollapseButton label="volume list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder="filter by name or path…"
          aria-label="Filter volumes by name or path"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label="Volumes" onKeyDown={treeKeyDown}>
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
                name={sec.label}
                title={sec.about}
                count={
                  <span className="etree-count" aria-label={`${all.length} ${sec.label} volumes`}>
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
            nothing matches the filter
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
          crumbs={sec ? [{ label: "Volumes", onClick: () => select(null) }, { label: sec.label }] : [{ label: "Volumes" }]}
          actions={
            (!sec || sec.id === "dynamic") && (
              <button type="button" className="console-primary" onClick={() => setShowCreate(true)}>
                + New volume
              </button>
            )
          }
        />
        <div className="console-detail-body">
          {(sec ? [sec] : SECTIONS).map((s) => (
            <p className="settings-help" key={s.id}>
              {!sec && <strong>{s.label}: </strong>}
              {s.about}
            </p>
          ))}
          <p className="settings-help">
            &ldquo;Bound by&rdquo; lists the static-config agents that bind a volume; a runtime-created agent
            may bind one without appearing there.
          </p>
          {loaded && sec && items.every((i) => i.section !== sec.id) && (
            <p className="settings-help">
              {sec.id === "ephemeral"
                ? "No live ephemeral volumes. They appear here while a run that created one is active."
                : sec.id === "static"
                  ? "No static volumes in the loomcycle yaml."
                  : "No dynamic volumes yet. Create one here."}
            </p>
          )}
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Volumes</h2>
      </div>
      {err && <div className="settings-error">Failed to load volumes: {err}</div>}
      {actionErr && <div className="settings-error">{actionErr}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={380}
        storageKey="loomcycle.split.volumes"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="volume list" onExpand={() => setTreeHidden(false)} />}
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
            setActionErr(`Purge failed: ${m}`);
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
  const marks: string[] = [String(it.v.mode)];
  if (it.section !== "ephemeral") {
    if (it.v.default) marks.push("default");
    if (it.v.dynamic_root) marks.push("dynamic root");
  } else {
    marks.push(`run ${it.v.root_run_id.slice(0, 12)}`);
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
      title={[it.name, it.v.path, agents > 0 ? `bound by ${agents} agent${agents === 1 ? "" : "s"}` : ""].filter(Boolean).join(" — ")}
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
          <span className="etree-count" aria-label={`bound by ${agents} agents`}>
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
  const sec = SECTIONS.find((s) => s.id === it.section)!;
  const v = it.v;
  const pv = it.section !== "ephemeral" ? it.v : undefined;
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: sec.label, onClick: onSelectSection }, { label: it.name }]}
        actions={
          (onDelete || onPurge) && (
            <>
              {onDelete && (
                <button type="button" onClick={onDelete} title="Unmap the volume: removes the mapping, keeps the files on disk">
                  Delete
                </button>
              )}
              {onPurge && (
                <button
                  type="button"
                  className="danger"
                  onClick={onPurge}
                  title="Destructive: removes the mapping AND deletes the directory tree"
                >
                  Purge…
                </button>
              )}
            </>
          )
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["source", it.section],
            ["path", v.path ? <code key="p">{v.path}</code> : "—"],
            ["mode", <code key="m">{String(v.mode)}</code>],
            ["default", pv?.default ? "yes" : null],
            ["dynamic root", pv?.dynamic_root ? "yes — dynamic volumes are provisioned inside it" : null],
            [
              "run",
              it.section === "ephemeral" ? (
                <Link key="r" to={`/agents?run=${encodeURIComponent(it.v.root_run_id)}`}>
                  <code>{it.v.root_run_id}</code>
                </Link>
              ) : null,
            ],
            ["created", v.created_at ? <time dateTime={v.created_at}>{v.created_at}</time> : null],
          ]}
        />
        {it.section !== "ephemeral" && (
          <>
            <div className="console-section-label">bound by</div>
            {agents.length > 0 ? (
              <div className="etree-marks volumes-agents">
                {agents.map((a) => (
                  <span key={a} className="console-mark">
                    {a}
                  </span>
                ))}
              </div>
            ) : (
              <p className="settings-help">No static-config agent binds it.</p>
            )}
            <p className="settings-help">
              Static-config agents only: a runtime-created agent may bind this volume without appearing here
              {onPurge ? ", so check before a purge." : "."}
            </p>
          </>
        )}
        <p className="settings-help">{sec.about}</p>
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
        <h3>Purge volume · {volume.name}</h3>
        <div className="warning-banner">
          This is <strong>destructive</strong>. Purge removes the mapping AND
          recursively deletes the directory tree
          {volume.path ? (
            <>
              {" "}
              (<code className="mono">{volume.path}</code>)
            </>
          ) : null}{" "}
          on disk. This cannot be undone. To unmap without deleting files, use
          Delete instead. <strong>A runtime-created agent may still be using this
          volume even if “bound by” shows none</strong> — that column reflects
          static-config agents only.
        </div>
        <div className="library-modal-fields">
          <label className="library-modal-field">
            <span>
              Type the volume name <code className="mono">{volume.name}</code> to confirm
            </span>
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
            Cancel
          </button>
          <button
            type="button"
            className="danger"
            onClick={submit}
            disabled={!confirmed || submitting}
          >
            {submitting ? "Purging…" : "Purge"}
          </button>
        </div>
      </div>
    </div>
  );
}

