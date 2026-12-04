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
  if (n <= 0) return null;
  return (
    <span className="etree-marks">
      <span className="console-mark console-mark-warn" title={title}>
        {n} queued
      </span>
    </span>
  );
}

export default function LanesView() {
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
    const t = setInterval(refresh, POLL_MS);
    return () => {
      mounted = false;
      clearInterval(t);
    };
  }, [live]);

  const stats = view?.kind === "capped" || view?.kind === "uncapped" ? view.stats : null;
  const selected = stats ? resolveSelection(selection, stats) : selection;
  const selKey = laneKeyString(selected);
  const select = (k: LaneKey) => setSelection(k);

  const status = !live ? "paused" : at ? `live · ${at.toLocaleTimeString()}` : "loading…";

  const note =
    view === null
      ? "loading…"
      : view.kind === "not_wired"
        ? "Concurrency accounting is not wired on this instance."
        : view.kind === "forbidden"
          ? "Lane counts are visible to an operator admin only."
          : null;

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count" title={`refreshed every ${POLL_MS / 1000} s`}>
          {status}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn"
            onClick={() => setLive(!live)}
            title={live ? "Stop refreshing, to read the counts as they are" : "Refresh every few seconds again"}
          >
            {live ? "Pause" : "Resume"}
          </button>
          <CollapseButton label="lane list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        {note && <p className="console-tree-note">{note}</p>}
        {view?.kind === "error" && <p className="console-tree-note">{view.message}</p>}
        {stats && (
          <ul className="etree" role="tree" aria-label="Lanes" onKeyDown={treeKeyDown}>
            <TreeItem
              depth={0}
              expandable={false}
              expanded={false}
              onToggle={() => {}}
              selected={selKey === "queue"}
              onSelect={() => select({ kind: "queue" })}
              tabbable={selKey === "queue"}
              name="run queue"
              title={`${stats.active} runs hold a slot, ${stats.queued} wait for one`}
              marks={<QueuedMark n={stats.queued} title="runs waiting for a run slot" />}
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
                  marks={<QueuedMark n={providerQueued(p)} title="calls waiting in a lane or for a model slot" />}
                  count={<span className="etree-count">{providerLoad(p)}</span>}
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
                        title={laneSummary(kind, l)}
                        marks={<QueuedMark n={l.queued} title="calls waiting for a slot in this lane" />}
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
            No provider caps model calls; set <code>max_concurrent</code> / <code>lanes</code> /{" "}
            <code>max_models_in_flight</code> under <code>providers.&lt;id&gt;</code>.
          </p>
        )}
      </div>
      <div className="console-pager">
        <span className="console-tree-count">this replica&rsquo;s counts</span>
      </div>
    </div>
  );

  let detail;
  if (!stats) {
    detail = (
      <div className="console-detail">
        <DetailHeader crumbs={[{ label: "Lanes" }]} />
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
        <h2>Lanes</h2>
        <span className="settings-muted">runs waiting for a run slot, and model calls waiting in each provider&rsquo;s lanes</span>
      </div>
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={400}
        storageKey="loomcycle.split.lanes"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="lane list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function LanesAbout() {
  return (
    <p className="settings-help">
      A run holds a run slot while it executes; past the cap it waits in the run queue. Each model call then takes a
      slot in its provider&rsquo;s lane for its kind of model (chat, decision, embedder), and a provider may also cap
      how many models compute at once. The counts are this replica&rsquo;s, from <code>GET /v1/_concurrency/stats</code>.
    </p>
  );
}

function QueueDetail({ stats }: { stats: ConcurrencyStatsResponse }) {
  const perUser = Object.entries(stats.per_user ?? {}).sort(([a], [b]) => a.localeCompare(b));
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Lanes" }, { label: "run queue" }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["active", String(stats.active)],
            ["queued", String(stats.queued)],
            ["lent", String(stats.lent ?? 0)],
          ]}
        />
        <p className="settings-help">
          <strong>Active</strong> runs hold a run slot; <strong>queued</strong> ones wait for one.{" "}
          <strong>Lent</strong> runs gave their slot back while a model call waits in a provider lane; they count
          against the queue bound with the queued runs.
        </p>
        <div className="console-section-label">runs per user</div>
        {stats.per_user === undefined ? (
          <p className="settings-muted">No per-user cap is set, so runs are not counted per user.</p>
        ) : perUser.length === 0 ? (
          <p className="settings-muted">No user holds a run.</p>
        ) : (
          <MetaGrid rows={perUser.map(([user, n]) => [user, String(n)])} />
        )}
        <div className="console-section-label">about lanes</div>
        <LanesAbout />
      </div>
    </div>
  );
}

function ProviderDetail({ id, p, onLane }: { id: string; p: ProviderGateStat; onLane: (lane: string) => void }) {
  const lanes = sortedLanes(p);
  const models = modelsInFlight(p);
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Lanes" }, { label: id }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["lanes", lanes.length > 0 ? lanes.map(([k]) => k).join(", ") : "none: this provider caps only models in flight"],
            ["models computing", String(models.length)],
            ["waiting for a model", (p.model_waiters ?? 0) > 0 ? String(p.model_waiters) : null],
          ]}
        />
        {lanes.length > 0 && (
          <>
            <div className="console-section-label">lanes</div>
            <table className="settings-table lanes-table">
              <thead>
                <tr>
                  <th>lane</th>
                  <th>active</th>
                  <th>reserved</th>
                  <th>queued</th>
                  <th>grants</th>
                  <th>preemptions</th>
                </tr>
              </thead>
              <tbody>
                {lanes.map(([kind, l]) => (
                  <tr key={kind} title={laneSummary(kind, l)} onClick={() => onLane(kind)}>
                    <td>{kind}</td>
                    <td>{laneActive(l)}</td>
                    <td>{l.reserved}</td>
                    <td>{laneQueued(l)}</td>
                    <td>{l.grants}</td>
                    <td>{l.preemptions}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </>
        )}
        <div className="console-section-label">models in flight</div>
        {models.length === 0 ? (
          <p className="settings-muted">No model is computing.</p>
        ) : (
          <MetaGrid rows={models.map(([model, n]) => [model, `${n} call${n === 1 ? "" : "s"}`])} />
        )}
        <p className="settings-help">
          The number of models is what <code>max_models_in_flight</code> caps; a model&rsquo;s count includes calls
          still queued in its lane.
        </p>
      </div>
    </div>
  );
}

function LaneDetail({ id, kind, l, onProvider }: { id: string; kind: string; l: LaneStat; onProvider: () => void }) {
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Lanes" }, { label: id, onClick: onProvider }, { label: kind }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["active", laneActive(l)],
            ["reserved", String(l.reserved)],
            ["queued", String(l.queued)],
            ["background", l.queued_background > 0 ? `${l.queued_background} of the queued` : null],
            ["on model cap", (l.blocked_on_model ?? 0) > 0 ? `${l.blocked_on_model} of the queued` : null],
            ["grants", l.grants.toLocaleString()],
            ["preemptions", l.preemptions.toLocaleString()],
          ]}
        />
        <p className="settings-help">
          <strong>Active</strong> is the calls in flight against the lane&rsquo;s cap. <strong>Reserved</strong> slots
          are idle but held for the run that last used them, and are given up to a waiter (a{" "}
          <strong>preemption</strong>). <strong>Queued</strong> calls wait for a slot: <strong>background</strong> ones
          are maintenance work, and those <strong>on model cap</strong> wait for their model&rsquo;s own cap even while
          a slot is free. <strong>Grants</strong> counts the calls admitted since the lane was built.
        </p>
      </div>
    </div>
  );
}
