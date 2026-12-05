import { useEffect, useMemo, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import { deleteChannel, listChannels, type ChannelDescriptor } from "../api";
import Splitter from "../components/Splitter";
import ChannelEditModal from "../components/ChannelEditModal";
import { CollapseButton, DetailHeader, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import ChannelDetail from "./channels/ChannelDetail";
import { SECTIONS, displayName, groupChannels, groupWorkspaces, sectionText, type ChannelSection } from "./channels/sections";
import { useChannelsT } from "../i18n/channels";

// The Channels page (/channels): the operator-declared channels as the two-pane
// console of the Documents, Memory, Ontology, Review and Schedules pages — the
// channels on the left in sections by where they come from (runtime, yaml, the
// workspaces' own under each workspace, the runtime's own _system/*, orphans, and
// the document change feeds, closed), the selected one on the right: what it is,
// its recent messages, and a tab each to publish, broadcast, await and release. A
// workspace's channel is shown read-only.

const REFRESH_MS = 10_000;

export default function ChannelsView() {
  const t = useChannelsT();
  const f = useFormat();
  const [channels, setChannels] = useState<ChannelDescriptor[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [filter, setFilter] = useState("");
  const [selectedName, setSelectedName] = useState<string>("");
  const [closed, setClosed] = useState<ReadonlySet<ChannelSection>>(
    () => new Set(SECTIONS.filter((s) => s.closed).map((s) => s.id)),
  );
  // Workspaces folded in the "workspaces" section, by id; each starts open.
  const [closedWs, setClosedWs] = useState<ReadonlySet<string>>(() => new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.channels.collapsed.tree");
  const [modalState, setModalState] = useState<{ kind: "create" } | { kind: "edit"; channel: ChannelDescriptor } | null>(
    null,
  );
  const [deleteErr, setDeleteErr] = useState<string | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);
  const triggerRefresh = () => setRefreshTick((n) => n + 1);

  useEffect(() => {
    let cancelled = false;
    const fetchOnce = async () => {
      try {
        const r = await listChannels();
        if (cancelled) return;
        setChannels(r.channels ?? []);
        setErr(null);
        setLoaded(true);
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      }
    };
    void fetchOnce();
    const timer = setInterval(fetchOnce, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [refreshTick]);

  const groups = useMemo(() => groupChannels(channels, filter), [channels, filter]);
  const workspaces = useMemo(() => groupWorkspaces(groups.workspace, t), [groups, t]);
  const filtering = filter.trim() !== "";

  // Select the first channel of the first open section on load, so the right pane
  // has something to show.
  useEffect(() => {
    if (selectedName && channels.some((c) => c.name === selectedName)) return;
    // The workspaces section in the order its tree draws it, by workspace.
    const first = SECTIONS.filter((s) => !s.closed).flatMap((s) =>
      s.id === "workspace" ? workspaces.flatMap((w) => w.channels) : groups[s.id],
    )[0];
    setSelectedName(first?.name ?? "");
  }, [channels, groups, workspaces, selectedName]);

  const selected = useMemo(() => channels.find((c) => c.name === selectedName), [channels, selectedName]);

  const toggle = (id: ChannelSection) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });
  const toggleWs = (id: string) =>
    setClosedWs((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  const handleDelete = async (channel: ChannelDescriptor) => {
    if (!window.confirm(t("channels.page.confirmDelete", { name: channel.name }))) {
      return;
    }
    setDeleteErr(null);
    try {
      await deleteChannel(channel.name);
      if (selectedName === channel.name) setSelectedName("");
      triggerRefresh();
    } catch (e) {
      setDeleteErr(e instanceof Error ? e.message : String(e));
    }
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {t("channels.page.count", { count: channels.length })}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={triggerRefresh}
            title={t("channels.page.reload")}
            aria-label={t("channels.page.reload")}
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setModalState({ kind: "create" })}
            title={t("channels.page.newTitle")}
          >
            {t("channels.page.new")}
          </button>
          <CollapseButton label={t("channels.page.listPane")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("channels.page.filter")}
          aria-label={t("channels.page.filterLabel")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("channels.page.tree")} onKeyDown={treeKeyDown}>
          {SECTIONS.map((sec) => {
            const rows = groups[sec.id];
            if (rows.length === 0) return null;
            // A filter opens every section it finds something in.
            const open = filtering || !closed.has(sec.id);
            const text = sectionText(sec.id, t);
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
                tabbable={!selected && sec.id === SECTIONS.find((s) => groups[s.id].length > 0)?.id}
                name={text.label}
                title={text.title}
                count={
                  <span className="etree-count" aria-label={t("channels.page.sectionCount", { count: rows.length })}>
                    {f.number(rows.length)}
                  </span>
                }
              >
                {sec.id === "workspace"
                  ? workspaces.map((w) => (
                      <TreeItem
                        key={w.id}
                        depth={1}
                        expandable
                        expanded={filtering || !closedWs.has(w.id)}
                        onToggle={() => toggleWs(w.id)}
                        selected={false}
                        onSelect={() => toggleWs(w.id)}
                        tabbable={false}
                        name={w.label}
                        title={w.title}
                        count={
                          <span
                            className="etree-count"
                            aria-label={t("channels.page.sectionCount", { count: w.channels.length })}
                          >
                            {f.number(w.channels.length)}
                          </span>
                        }
                      >
                        {w.channels.map((c) => (
                          <ChannelRow
                            key={c.name}
                            c={c}
                            depth={2}
                            selected={c.name === selectedName}
                            onSelect={() => setSelectedName(c.name)}
                          />
                        ))}
                      </TreeItem>
                    ))
                  : rows.map((c) => (
                      <ChannelRow
                        key={c.name}
                        c={c}
                        depth={1}
                        selected={c.name === selectedName}
                        onSelect={() => setSelectedName(c.name)}
                      />
                    ))}
              </TreeItem>
            );
          })}
        </ul>
        {loaded && SECTIONS.every((s) => groups[s.id].length === 0) && (
          <p className="console-tree-note" role="status">
            {filtering ? t("channels.page.noMatch") : t("channels.page.none")}
          </p>
        )}
      </div>
    </div>
  );

  const detail = selected ? (
    <ChannelDetail
      key={selected.name}
      channel={selected}
      onEdit={() => setModalState({ kind: "edit", channel: selected })}
      onDelete={() => void handleDelete(selected)}
      onChanged={triggerRefresh}
    />
  ) : (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("channels.page.crumb") }]} />
      <div className="console-detail-body">
        <p className="settings-help">
          {loaded && channels.length === 0
            ? t("channels.page.emptyHelp")
            : t("channels.page.selectHelp")}
        </p>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("channels.page.title")}</h2>
      </div>
      {err && <div className="settings-error">{t("channels.page.loadFailed", { error: err })}</div>}
      {deleteErr && <div className="settings-error">{deleteErr}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={340}
        minLeftWidth={240}
        minRightWidth={380}
        storageKey="loomcycle.split.channels"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("channels.page.listPane")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>

      {modalState && (
        <ChannelEditModal
          mode={modalState.kind === "create" ? "create" : "edit"}
          existing={modalState.kind === "edit" ? modalState.channel : undefined}
          onClose={() => setModalState(null)}
          onSaved={(desc) => {
            setModalState(null);
            triggerRefresh();
            setSelectedName(desc.name);
          }}
        />
      )}
    </div>
  );
}

// ChannelRow is one channel on one line: its name, marks (hold, held, hooks; for a
// workspace's channel who publishes and whether it wakes), and its message count
// on the right.
function ChannelRow({
  c,
  depth,
  selected,
  onSelect,
}: {
  c: ChannelDescriptor;
  depth: number;
  selected: boolean;
  onSelect: () => void;
}) {
  const t = useChannelsT();
  const f = useFormat();
  const marks: { text: string; warn?: boolean; title: string }[] = [];
  if (c.hold) {
    const held = c.held_count ?? 0;
    marks.push({
      text: held > 0 ? t("channels.row.held", { count: held }) : t("channels.row.hold"),
      warn: held > 0,
      title: t("channels.row.holdTitle"),
    });
  }
  if ((c.awaiting_hooks_count ?? 0) > 0) {
    marks.push({
      text: t("channels.row.awaitingHooks", { count: c.awaiting_hooks_count ?? 0 }),
      warn: true,
      title: t("channels.row.awaitingHooksTitle"),
    });
  }
  if (c.scope === "user" || c.scope === "agent") marks.push({ text: c.scope, title: `scope=${c.scope}` });
  if (c.workspace) {
    const from = c.workspace.from;
    marks.push({
      text: t("channels.row.from", { from }),
      title:
        from === "agent"
          ? t("channels.row.fromAgent")
          : from === "runtime"
            ? t("channels.row.fromRuntime")
            : t("channels.row.fromApp"),
    });
    if (c.workspace.wake) marks.push({ text: t("channels.row.wake"), title: t("channels.row.wakeTitle") });
  }
  const n = c.message_count;
  return (
    <TreeItem
      depth={depth}
      expandable={false}
      expanded={false}
      onToggle={() => {}}
      selected={selected}
      onSelect={onSelect}
      tabbable={selected}
      name={displayName(c)}
      title={[displayName(c), c.description, t("channels.row.messages", { count: n })].filter(Boolean).join(" — ")}
      marks={
        marks.length > 0 ? (
          <span className="etree-marks">
            {marks.map((m) => (
              <span key={m.text} className={`console-mark${m.warn ? " console-mark-warn" : ""}`} title={m.title}>
                {m.text}
              </span>
            ))}
          </span>
        ) : undefined
      }
      count={
        <span className="etree-count" aria-label={t("channels.row.messagesLabel", { count: n })}>
          {f.number(n)}
        </span>
      }
    />
  );
}
