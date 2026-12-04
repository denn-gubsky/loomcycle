import { type ReactNode, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { type ConfigTeamsResponse, type HealthReplica, type HealthResponse, getConfigTeams, getHealth } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import {
  type HealthTarget,
  TEAM_STATUS_TEXT,
  formatUptime,
  heartbeatAge,
  parseTargetKey,
  plural,
  removedCount,
  resolveTarget,
  targetKey,
  teamCounts,
  teamNeedsAttention,
  teamStatusLabel,
} from "./health/model";

// HealthView (/health) shows the server's liveness and build (the `health` /
// `doctor` CLIs), the replicas of a cluster, the configured teams and whether
// each was written (RFC GS), and the removed items stored definitions still name
// (RFC GW), as the two-pane console of the other pages: what there is on the
// left, the selected item on the right.

const POLL_MS = 15_000;
const LS_SELECTED = "loomcycle.health.selected";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function HealthView() {
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [healthErr, setHealthErr] = useState<string | null>(null);
  // null: not loaded yet, or a server without the route (the tree then has no teams).
  const [teams, setTeams] = useState<ConfigTeamsResponse | null>(null);
  const [checkedAt, setCheckedAt] = useState<Date | null>(null);
  const [picked, setPicked] = useState<HealthTarget | null>(() => parseTargetKey(localStorage.getItem(LS_SELECTED)));
  const [folded, setFolded] = useState<Set<string>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.health.collapsed.tree");

  const refresh = async () => {
    try {
      setHealth(await getHealth());
      setHealthErr(null);
    } catch (e) {
      setHealthErr(errText(e));
    }
    try {
      setTeams(await getConfigTeams());
    } catch {
      // An older server has no such route: the page shows liveness alone.
      setTeams(null);
    }
    setCheckedAt(new Date());
  };

  useEffect(() => {
    void refresh();
    const t = setInterval(refresh, POLL_MS);
    return () => clearInterval(t);
  }, []);

  const loaded = checkedAt !== null;
  const selected = loaded ? resolveTarget(picked, health, teams) : { kind: "server" as const };
  const selKey = targetKey(selected);
  const select = (t: HealthTarget) => {
    setPicked(t);
    localStorage.setItem(LS_SELECTED, targetKey(t));
  };
  const toggle = (key: string) =>
    setFolded((f) => {
      const n = new Set(f);
      if (n.has(key)) n.delete(key);
      else n.add(key);
      return n;
    });

  const replicas = health?.replicas ?? [];
  const teamList = teams?.teams ?? [];
  const attention = teamList.filter(teamNeedsAttention).length;
  const removed = removedCount(teams);
  const warnings = health?.warnings ?? [];

  const serverMark = healthErr ? (
    <span className="console-mark console-mark-warn">unreachable</span>
  ) : warnings.length > 0 ? (
    <span className="console-mark console-mark-warn">{plural(warnings.length, "warning")}</span>
  ) : health ? (
    <span className="console-mark">{health.ok ? "ok" : "degraded"}</span>
  ) : null;

  const leaf = (t: HealthTarget, name: string, marks?: ReactNode, count?: ReactNode, depth = 0) => {
    const key = targetKey(t);
    return (
      <TreeItem
        key={key}
        depth={depth}
        expandable={false}
        expanded={false}
        onToggle={() => {}}
        selected={key === selKey}
        onSelect={() => select(t)}
        tabbable={key === selKey}
        name={name}
        marks={marks}
        count={count}
      />
    );
  };

  const group = (t: HealthTarget, name: string, count: number, marks: ReactNode, children: ReactNode) => {
    const key = targetKey(t);
    return (
      <TreeItem
        key={key}
        depth={0}
        expandable={count > 0}
        expanded={!folded.has(key)}
        onToggle={() => toggle(key)}
        selected={key === selKey}
        onSelect={() => select(t)}
        tabbable={key === selKey}
        name={name}
        marks={marks}
        count={<span className="etree-count">{count}</span>}
      >
        {children}
      </TreeItem>
    );
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">{checkedAt ? `checked ${checkedAt.toLocaleTimeString()}` : "loading…"}</span>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn" onClick={() => void refresh()} title="Check again now">
            Refresh
          </button>
          <CollapseButton label="health list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label="Health" onKeyDown={treeKeyDown}>
          {leaf({ kind: "server" }, "Server", serverMark)}
          {replicas.length > 0 &&
            group(
              { kind: "replicas" },
              "Replicas",
              replicas.length,
              null,
              replicas.map((r) =>
                leaf(
                  { kind: "replica", id: r.id },
                  r.id,
                  r.id === health?.replica_id ? <span className="console-mark">this replica</span> : null,
                  undefined,
                  1,
                ),
              ),
            )}
          {teams &&
            group(
              { kind: "teams" },
              "Configured teams",
              teamList.length,
              attention > 0 ? <span className="console-mark console-mark-warn">{attention} not written</span> : null,
              teamList.map((t) =>
                leaf(
                  { kind: "team", name: t.name },
                  t.name,
                  teamNeedsAttention(t) ? <span className="console-mark console-mark-warn">{teamStatusLabel(t.status)}</span> : null,
                  undefined,
                  1,
                ),
              ),
            )}
          {removed > 0 &&
            leaf(
              { kind: "removed" },
              "Removed items",
              <span className="console-mark console-mark-warn">still named</span>,
              <span className="etree-count">{removed}</span>,
            )}
        </ul>
      </div>
    </div>
  );

  let detail: ReactNode;
  switch (selected.kind) {
    case "server":
      detail = <ServerDetail health={health} err={healthErr} />;
      break;
    case "replicas":
      detail = <ReplicasDetail replicas={replicas} self={health?.replica_id} onOpen={(id) => select({ kind: "replica", id })} />;
      break;
    case "replica": {
      const r = replicas.find((x) => x.id === selected.id);
      detail = r ? <ReplicaDetail replica={r} self={health?.replica_id} /> : null;
      break;
    }
    case "teams":
      detail = <TeamsDetail teams={teams} onOpen={(name) => select({ kind: "team", name })} />;
      break;
    case "team": {
      const t = teamList.find((x) => x.name === selected.name);
      detail = t ? <TeamDetail team={t} /> : null;
      break;
    }
    case "removed":
      detail = <RemovedDetail teams={teams} />;
      break;
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Health</h2>
        <span className="settings-muted">liveness, build and what the configuration wrote</span>
      </div>
      <Splitter
        className="console-split"
        defaultLeftWidth={260}
        minLeftWidth={200}
        minRightWidth={420}
        storageKey="loomcycle.split.health"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="health list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function ServerDetail({ health, err }: { health: HealthResponse | null; err: string | null }) {
  const warnings = health?.warnings ?? [];
  const bundle = health?.ui_bundle;
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Health" }, { label: "Server" }]} />
      <div className="console-detail-body">
        {err && <div className="settings-error">{err}</div>}
        {health ? (
          <MetaGrid
            rows={[
              [
                "status",
                <span key="s" className={"status-pill status-" + (health.ok ? "ok" : "warn")}>
                  {health.ok ? "ok" : "degraded"}
                </span>,
              ],
              ["version", <code key="v">{health.version || "unknown"}</code>],
              ["commit", health.commit ? <code key="c">{health.commit}</code> : null],
              ["built", health.built || null],
              ["uptime", health.uptime_seconds !== undefined ? formatUptime(health.uptime_seconds) : null],
              ["replica", health.replica_id ? <code key="r">{health.replica_id}</code> : null],
              ["metrics", health.metrics_enabled === undefined ? null : health.metrics_enabled ? "on" : "off"],
              [
                "web ui",
                bundle
                  ? [bundle.source, bundle.ui_version, bundle.fallback_reason ? `fell back: ${bundle.fallback_reason}` : ""]
                      .filter(Boolean)
                      .join(" · ")
                  : null,
              ],
              ["ui api level", health.ui_api_level !== undefined ? String(health.ui_api_level) : null],
            ]}
          />
        ) : (
          !err && <p className="settings-muted">loading…</p>
        )}
        {warnings.length > 0 && (
          <>
            <div className="console-section-label">warnings</div>
            <div className="settings-warning">
              <ul className="health-warnings">
                {warnings.map((w) => (
                  <li key={w}>{w}</li>
                ))}
              </ul>
            </div>
          </>
        )}
        <div className="console-section-label">deeper checks</div>
        <p className="settings-help">
          This is liveness and the running build (the <code>health</code> / <code>doctor</code> CLIs). For provider keys
          and storage, run <code>loomcycle doctor</code> where the binary is available.
        </p>
      </div>
    </div>
  );
}

function ReplicasDetail({ replicas, self, onOpen }: { replicas: HealthReplica[]; self?: string; onOpen: (id: string) => void }) {
  const now = new Date();
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Health" }, { label: "Replicas" }]} />
      <div className="console-detail-body">
        <table className="settings-table health-table">
          <thead>
            <tr>
              <th>replica</th>
              <th>host</th>
              <th>version</th>
              <th>last heartbeat</th>
            </tr>
          </thead>
          <tbody>
            {replicas.map((r) => (
              <tr key={r.id} onClick={() => onOpen(r.id)}>
                <td>
                  <code>{r.id}</code>
                  {r.id === self && <span className="console-mark"> this replica</span>}
                </td>
                <td>{r.hostname}</td>
                <td>
                  <code>{r.version}</code>
                </td>
                <td>{heartbeatAge(r.last_heartbeat_at, now)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}

function ReplicaDetail({ replica, self }: { replica: HealthReplica; self?: string }) {
  const now = new Date();
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Health" }, { label: "Replicas" }, { label: replica.id }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["replica", <code key="i">{replica.id}</code>],
            ["serving", replica.id === self ? "this page's requests" : null],
            ["host", replica.hostname],
            ["version", <code key="v">{replica.version}</code>],
            ["started", new Date(replica.started_at).toLocaleString()],
            ["heartbeat", heartbeatAge(replica.last_heartbeat_at, now)],
          ]}
        />
      </div>
    </div>
  );
}

function TeamsDetail({ teams, onOpen }: { teams: ConfigTeamsResponse | null; onOpen: (name: string) => void }) {
  const list = teams?.teams ?? [];
  const n = teamCounts(list);
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Health" }, { label: "Configured teams" }]} />
      <div className="console-detail-body">
        {teams?.reconcile_error && <div className="settings-error">{teams.reconcile_error}</div>}
        <MetaGrid
          rows={[
            ["teams", String(list.length)],
            ["written", list.length ? String(n.written) : null],
            ["conflict", n.conflict ? String(n.conflict) : null],
            ["not written", n.not_written ? String(n.not_written) : null],
            [
              "written at",
              list.length === 0
                ? null
                : teams?.reconciled_at
                  ? new Date(teams.reconciled_at).toLocaleString()
                  : "on another replica (the one that ran the boot)",
            ],
          ]}
        />
        {list.length === 0 ? (
          <p className="settings-muted">The configuration declares no teams.</p>
        ) : (
          <table className="settings-table health-table">
            <tbody>
              {list.map((t) => (
                <tr key={t.name} onClick={() => onOpen(t.name)}>
                  <td>
                    <code>{t.name}</code>
                  </td>
                  <td>
                    <span className={"status-pill status-" + (t.status === "written" ? "ok" : "warn")}>
                      {teamStatusLabel(t.status)}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        <div className="console-section-label">about</div>
        <p className="settings-help">
          The boot writes each team of the configuration&rsquo;s <code>teams:</code> into the shared tier, and only logs
          a name conflict or a refused team; this is where those show later. <Link to="/teams">Teams →</Link> the teams
          themselves.
        </p>
      </div>
    </div>
  );
}

function TeamDetail({ team }: { team: ConfigTeamsResponse["teams"][number] }) {
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Health" }, { label: "Configured teams" }, { label: team.name }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [
              "status",
              <span key="s">
                <span className={"status-pill status-" + (team.status === "written" ? "ok" : "warn")}>
                  {teamStatusLabel(team.status)}
                </span>{" "}
                <span className="settings-muted">{TEAM_STATUS_TEXT[team.status]}</span>
              </span>,
            ],
            ["active def", team.active_def_id ? <code key="d">{team.active_def_id}</code> : null],
            ["detail", team.detail || null],
          ]}
        />
        {team.status === "conflict" && (
          <p className="settings-help">
            Rename the configured team, or retire the one made over the API, then restart so the boot writes it.
          </p>
        )}
      </div>
    </div>
  );
}

// RemovedDetail shows what v1.172.0 removed that stored definitions still name
// (RFC GW P15 Q3): the runs on this replica whose definition named a removed tool
// or field and ran without it. The config list is empty on a v1.172.0 server (a
// config naming a removed item does not load) and is shown only if a server sends lines.
function RemovedDetail({ teams }: { teams: ConfigTeamsResponse | null }) {
  const config = teams?.deprecations?.config ?? [];
  const runs = teams?.deprecations?.runs ?? [];
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Health" }, { label: "Removed items" }]} />
      <div className="console-detail-body">
        <p className="settings-help">
          These were removed in v1.172.0. A run whose definition names one runs without it; fork the definition without
          it. <code>docs/MIGRATING-FROM-BASH.md</code> maps each to its replacement.
        </p>
        {config.length > 0 && (
          <>
            <div className="console-section-label">in the configuration</div>
            <ul className="deprecations-config">
              {config.map((line) => (
                <li key={line}>{line}</li>
              ))}
            </ul>
          </>
        )}
        {runs.length > 0 && (
          <>
            <div className="console-section-label">named by runs on this replica</div>
            <table className="settings-table deprecations-runs">
              <tbody>
                {runs.map((r) => (
                  <tr key={r.kind + ":" + r.name}>
                    <td>
                      <code>{r.name}</code>
                    </td>
                    <td>{r.kind}</td>
                    <td>{plural(r.count, "run")}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </>
        )}
      </div>
    </div>
  );
}
