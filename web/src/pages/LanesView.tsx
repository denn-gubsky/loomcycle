import { useEffect, useState } from "react";
import { type ConcurrencyStatsResponse, getConcurrencyStats, type LaneStat, type ProviderGateStat } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import {
  type LaneKey,
  type LanesView as LanesViewState,
  laneActive,
  laneKeyString,
  laneQueued,
  laneSummary,
  lanesView,
  modelsInFlight,
  providerLoad,
  providerQueued,
  resolveSelection,
  sortedLanes,
  sortedProviders,
} from "../lib/lanes";
import { useFormat } from "@loomcycle/i18n";
import { useSystemT } from "../i18n/system";

// LanesView — the Lanes page, a read-only live view of GET
// /v1/_concurrency/stats, as the two-pane console of the other pages: the run
// queue and each capped provider with its lanes (chat / decision / embedder) on
// the left, each with its load and a mark for what waits; the selected one on
// the right.
//
// Admin-only: the route falls to the /v1/_* catch-all (ScopeAdmin), so the page
// is in the admin group and a 403 is rendered as a state rather than an error.
// The counts are this replica's (docs/MULTI-REPLICA.md), so the view says so.

// POLL_MS: frequent enough to watch a queue drain, rare enough that an open tab
// is not a load source. Polling stops when the page unmounts or is paused.
const POLL_MS = 3_000;

const LS_SELECTED = "loomcycle.lanes.selected";

function readSelection(): LaneKey {
  try {
    const v = JSON.parse(localStorage.getItem(LS_SELECTED) ?? "null") as LaneKey | null;
    if (v && (v.kind === "queue" || v.kind === "provider" || v.kind === "lane")) return v;
  } catch {
    // A malformed entry falls back to the run queue.
  }
  return { kind: "queue" };
}

function QueuedMark({ n, title }: { n: number; title: string }) {
  const t = useSystemT();
  if (n <= 0) return null;
  return (
    <span className="etree-marks">
      <span className="console-mark console-mark-warn" title={title}>
        {t("system.lanes.queuedMark", { count: n })}
      </span>
    </span>
  );
}

export default function LanesView() {
  const t = useSystemT();
  const fmt = useFormat();
  const [view, setView] = useState<LanesViewState | null>(null);
  const [at, setAt] = useState<Date | null>(null);
  const [live, setLive] = useState(true);
  const [selection, setSelection] = useState<LaneKey>(readSelection);
  // Providers start open; this holds the ones the operator folded.
  const [folded, setFolded] = useState<Set<string>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.lanes.collapsed.tree");

  useEffect(() => localStorage.setItem(LS_SELECTED, JSON.stringify(selection)), [selection]);

  useEffect(() => {
    if (!live) return;
    let mounted = true;
    // One request at a time: a reply slower than POLL_MS would otherwise race
    // the next one and could paint older counts over newer.
    let inFlight = false;
    const refresh = async () => {
      // A hidden browser tab has nobody watching; skip the request.
      if (inFlight || document.hidden) return;
      inFlight = true;
      try {
        const r = await getConcurrencyStats();
        if (!mounted) return;
        setView(lanesView(r));
        setAt(new Date());
      } catch (e) {
        if (mounted) setView({ kind: "error", message: e instanceof Error ? e.message : String(e) });
      } finally {
        inFlight = false;
      }
    };
    void refresh();
    const timer = setInterval(refresh, POLL_MS);
    return () => {
      mounted = false;
      clearInterval(timer);
    };
  }, [live]);

  const stats = view?.kind === "capped" || view?.kind === "uncapped" ? view.stats : null;
  const selected = stats ? resolveSelection(selection, stats) : selection;
  const selKey = laneKeyString(selected);
  const select = (k: LaneKey) => setSelection(k);

  const status = !live
    ? t("system.lanes.paused")
    : at
      ? t("system.lanes.live", { time: fmt.time(at, true) })
      : t("system.common.loading");

  const note =
    view === null
      ? t("system.common.loading")
      : view.kind === "not_wired"
        ? t("system.lanes.notWired")
        : view.kind === "forbidden"
          ? t("system.lanes.forbidden")
          : null;

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count" title={t("system.lanes.refreshedEvery", { seconds: POLL_MS / 1000 })}>
          {status}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn"
            onClick={() => setLive(!live)}
            title={live ? t("system.lanes.pauseTitle") : t("system.lanes.resumeTitle")}
          >
            {live ? t("system.lanes.pause") : t("system.lanes.resume")}
          </button>
          <CollapseButton label={t("system.lanes.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        {note && <p className="console-tree-note">{note}</p>}
        {view?.kind === "error" && <p className="console-tree-note">{view.message}</p>}
        {stats && (
          <ul className="etree" role="tree" aria-label={t("system.lanes.title")} onKeyDown={treeKeyDown}>
            <TreeItem
              depth={0}
              expandable={false}
              expanded={false}
              onToggle={() => {}}
              selected={selKey === "queue"}
              onSelect={() => select({ kind: "queue" })}
              tabbable={selKey === "queue"}
              name={t("system.lanes.runQueue")}
              title={t("system.lanes.queueTitle", { active: stats.active, queued: stats.queued })}
              marks={<QueuedMark n={stats.queued} title={t("system.lanes.queueMarkTitle")} />}
              count={<span className="etree-count">{stats.active}</span>}
            />
            {sortedProviders(stats.providers).map(([id, p]) => {
              const pk = laneKeyString({ kind: "provider", id });
              const lanes = sortedLanes(p);
              const open = !folded.has(id);
              return (
                <TreeItem
                  key={id}
                  depth={0}
                  expandable={lanes.length > 0}
                  expanded={open}
                  onToggle={() =>
                    setFolded((f) => {
                      const n = new Set(f);
                      if (n.has(id)) n.delete(id);
                      else n.add(id);
                      return n;
                    })
                  }
                  selected={selKey === pk}
                  onSelect={() => select({ kind: "provider", id })}
                  tabbable={selKey === pk}
                  name={id}
                  marks={<QueuedMark n={providerQueued(p)} title={t("system.lanes.providerMarkTitle")} />}
                  count={<span className="etree-count">{providerLoad(p, t)}</span>}
                >
                  {lanes.map(([kind, l]) => {
                    const lk = laneKeyString({ kind: "lane", id, lane: kind });
                    return (
                      <TreeItem
                        key={kind}
                        depth={1}
                        expandable={false}
                        expanded={false}
                        onToggle={() => {}}
                        selected={selKey === lk}
                        onSelect={() => select({ kind: "lane", id, lane: kind })}
                        tabbable={selKey === lk}
                        name={kind}
                        title={laneSummary(kind, l, t)}
                        marks={<QueuedMark n={l.queued} title={t("system.lanes.laneMarkTitle")} />}
                        count={<span className="etree-count">{laneActive(l)}</span>}
                      />
                    );
                  })}
                </TreeItem>
              );
            })}
          </ul>
        )}
        {view?.kind === "uncapped" && (
          <p className="console-tree-note">
            {t.rich("system.lanes.uncapped", {
              maxConcurrent: <code>{/* i18n-allow: config key */}max_concurrent</code>,
              lanes: <code>{/* i18n-allow: config key */}lanes</code>,
              maxModels: <code>{/* i18n-allow: config key */}max_models_in_flight</code>,
              providers: <code>{/* i18n-allow: config key */}providers.&lt;id&gt;</code>,
            })}
          </p>
        )}
      </div>
      <div className="console-pager">
        <span className="console-tree-count">{t("system.lanes.thisReplica")}</span>
      </div>
    </div>
  );

  let detail;
  if (!stats) {
    detail = (
      <div className="console-detail">
        <DetailHeader crumbs={[{ label: t("system.lanes.title") }]} />
        <div className="console-detail-body">
          {view?.kind === "error" && <div className="settings-error">{view.message}</div>}
          <LanesAbout />
        </div>
      </div>
    );
  } else if (selected.kind === "queue") {
    detail = <QueueDetail stats={stats} />;
  } else {
    const p = stats.providers![selected.id]!;
    detail =
      selected.kind === "provider" ? (
        <ProviderDetail id={selected.id} p={p} onLane={(lane) => select({ kind: "lane", id: selected.id, lane })} />
      ) : (
        <LaneDetail
          id={selected.id}
          kind={selected.lane}
          l={p.lanes![selected.lane]!}
          onProvider={() => select({ kind: "provider", id: selected.id })}
        />
      );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.lanes.title")}</h2>
        <span className="settings-muted">{t("system.lanes.subtitle")}</span>
      </div>
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={400}
        storageKey="loomcycle.split.lanes"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("system.lanes.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function LanesAbout() {
  const t = useSystemT();
  return (
    <p className="settings-help">{t.rich("system.lanes.about", { route: <code>{/* i18n-allow: API route */}GET /v1/_concurrency/stats</code> })}</p>
  );
}

function QueueDetail({ stats }: { stats: ConcurrencyStatsResponse }) {
  const t = useSystemT();
  const perUser = Object.entries(stats.per_user ?? {}).sort(([a], [b]) => a.localeCompare(b));
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.lanes.title") }, { label: t("system.lanes.runQueue") }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("system.lanes.meta.active"), String(stats.active)],
            [t("system.lanes.meta.queued"), String(stats.queued)],
            [t("system.lanes.meta.lent"), String(stats.lent ?? 0)],
          ]}
        />
        <p className="settings-help">
          {t.rich("system.lanes.queueHelp", {
            active: <strong>{t("system.lanes.term.active")}</strong>,
            queued: <strong>{t("system.lanes.term.queuedRuns")}</strong>,
            lent: <strong>{t("system.lanes.term.lent")}</strong>,
          })}
        </p>
        <div className="console-section-label">{t("system.lanes.perUser")}</div>
        {stats.per_user === undefined ? (
          <p className="settings-muted">{t("system.lanes.noPerUserCap")}</p>
        ) : perUser.length === 0 ? (
          <p className="settings-muted">{t("system.lanes.noUserRuns")}</p>
        ) : (
          <MetaGrid rows={perUser.map(([user, n]) => [user, String(n)])} />
        )}
        <div className="console-section-label">{t("system.lanes.aboutLabel")}</div>
        <LanesAbout />
      </div>
    </div>
  );
}

function ProviderDetail({ id, p, onLane }: { id: string; p: ProviderGateStat; onLane: (lane: string) => void }) {
  const t = useSystemT();
  const lanes = sortedLanes(p);
  const models = modelsInFlight(p);
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.lanes.title") }, { label: id }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("system.lanes.meta.lanes"), lanes.length > 0 ? lanes.map(([k]) => k).join(", ") : t("system.lanes.noLanes")],
            [t("system.lanes.meta.modelsComputing"), String(models.length)],
            [t("system.lanes.meta.waitingForModel"), (p.model_waiters ?? 0) > 0 ? String(p.model_waiters) : null],
          ]}
        />
        {lanes.length > 0 && (
          <>
            <div className="console-section-label">{t("system.lanes.meta.lanes")}</div>
            <table className="settings-table lanes-table">
              <thead>
                <tr>
                  <th>{t("system.lanes.meta.lane")}</th>
                  <th>{t("system.lanes.meta.active")}</th>
                  <th>{t("system.lanes.meta.reserved")}</th>
                  <th>{t("system.lanes.meta.queued")}</th>
                  <th>{t("system.lanes.meta.grants")}</th>
                  <th>{t("system.lanes.meta.preemptions")}</th>
                </tr>
              </thead>
              <tbody>
                {lanes.map(([kind, l]) => (
                  <tr key={kind} title={laneSummary(kind, l, t)} onClick={() => onLane(kind)}>
                    <td>{kind}</td>
                    <td>{laneActive(l)}</td>
                    <td>{l.reserved}</td>
                    <td>{laneQueued(l, t)}</td>
                    <td>{l.grants}</td>
                    <td>{l.preemptions}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </>
        )}
        <div className="console-section-label">{t("system.lanes.modelsInFlight")}</div>
        {models.length === 0 ? (
          <p className="settings-muted">{t("system.lanes.noModels")}</p>
        ) : (
          <MetaGrid rows={models.map(([model, n]) => [model, t("system.lanes.callCount", { count: n })])} />
        )}
        <p className="settings-help">
          {t.rich("system.lanes.modelsHelp", { cap: <code>{/* i18n-allow: config key */}max_models_in_flight</code> })}
        </p>
      </div>
    </div>
  );
}

function LaneDetail({ id, kind, l, onProvider }: { id: string; kind: string; l: LaneStat; onProvider: () => void }) {
  const t = useSystemT();
  const fmt = useFormat();
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.lanes.title") }, { label: id, onClick: onProvider }, { label: kind }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("system.lanes.meta.active"), laneActive(l)],
            [t("system.lanes.meta.reserved"), String(l.reserved)],
            [t("system.lanes.meta.queued"), String(l.queued)],
            [
              t("system.lanes.meta.background"),
              l.queued_background > 0 ? t("system.lanes.ofQueued", { count: l.queued_background }) : null,
            ],
            [
              t("system.lanes.meta.onModelCap"),
              (l.blocked_on_model ?? 0) > 0 ? t("system.lanes.ofQueued", { count: l.blocked_on_model ?? 0 }) : null,
            ],
            [t("system.lanes.meta.grants"), fmt.number(l.grants)],
            [t("system.lanes.meta.preemptions"), fmt.number(l.preemptions)],
          ]}
        />
        <p className="settings-help">
          {t.rich("system.lanes.laneHelp", {
            active: <strong>{t("system.lanes.term.active")}</strong>,
            reserved: <strong>{t("system.lanes.term.reserved")}</strong>,
            preemption: <strong>{t("system.lanes.term.preemption")}</strong>,
            queued: <strong>{t("system.lanes.term.queued")}</strong>,
            background: <strong>{t("system.lanes.term.background")}</strong>,
            onModelCap: <strong>{t("system.lanes.term.onModelCap")}</strong>,
            grants: <strong>{t("system.lanes.term.grants")}</strong>,
          })}
        </p>
      </div>
    </div>
  );
}
