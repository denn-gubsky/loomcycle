import { type ReactNode, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { type CodeAuthoring, type ConfigTeamsResponse, type HealthReplica, type HealthResponse, getCodeAuthoring, getConfigTeams, getHealth } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { useFormat } from "@loomcycle/i18n";
import { useSystemT } from "../i18n/system";
import {
  type HealthTarget,
  formatUptime,
  heartbeatAge,
  parseTargetKey,
  removedCount,
  resolveTarget,
  targetKey,
  teamCounts,
  teamNeedsAttention,
  teamStatusLabel,
  teamStatusText,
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
  const t = useSystemT();
  const fmt = useFormat();
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [healthErr, setHealthErr] = useState<string | null>(null);
  // null: not loaded yet, or a server without the route (the tree then has no teams).
  const [teams, setTeams] = useState<ConfigTeamsResponse | null>(null);
  // null: not loaded yet, or a server without the route.
  const [authoring, setAuthoring] = useState<CodeAuthoring | null>(null);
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
    try {
      setAuthoring(await getCodeAuthoring());
    } catch {
      setAuthoring(null);
    }
    setCheckedAt(new Date());
  };

  useEffect(() => {
    void refresh();
    const timer = setInterval(refresh, POLL_MS);
    return () => clearInterval(timer);
  }, []);

  const loaded = checkedAt !== null;
  const selected = loaded ? resolveTarget(picked, health, teams) : { kind: "server" as const };
  const selKey = targetKey(selected);
  const select = (target: HealthTarget) => {
    setPicked(target);
    localStorage.setItem(LS_SELECTED, targetKey(target));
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
    <span className="console-mark console-mark-warn">{t("system.health.unreachable")}</span>
  ) : warnings.length > 0 ? (
    <span className="console-mark console-mark-warn">{t("system.health.warningCount", { count: warnings.length })}</span>
  ) : health ? (
    <span className="console-mark">{health.ok ? t("system.health.ok") : t("system.health.degraded")}</span>
  ) : null;

  const leaf = (target: HealthTarget, name: string, marks?: ReactNode, count?: ReactNode, depth = 0) => {
    const key = targetKey(target);
    return (
      <TreeItem
        key={key}
        depth={depth}
        expandable={false}
        expanded={false}
        onToggle={() => {}}
        selected={key === selKey}
        onSelect={() => select(target)}
        tabbable={key === selKey}
        name={name}
        marks={marks}
        count={count}
      />
    );
  };

  const group = (target: HealthTarget, name: string, count: number, marks: ReactNode, children: ReactNode) => {
    const key = targetKey(target);
    return (
      <TreeItem
        key={key}
        depth={0}
        expandable={count > 0}
        expanded={!folded.has(key)}
        onToggle={() => toggle(key)}
        selected={key === selKey}
        onSelect={() => select(target)}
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
        <span className="console-tree-count">{checkedAt ? t("system.health.checked", { time: fmt.time(checkedAt, true) }) : t("system.common.loading")}</span>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn" onClick={() => void refresh()} title={t("system.health.checkAgain")}>
            {t("system.common.refresh")}
          </button>
          <CollapseButton label={t("system.health.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("system.health.title")} onKeyDown={treeKeyDown}>
          {leaf({ kind: "server" }, t("system.health.server"), serverMark)}
          {replicas.length > 0 &&
            group(
              { kind: "replicas" },
              t("system.health.replicas"),
              replicas.length,
              null,
              replicas.map((r) =>
                leaf(
                  { kind: "replica", id: r.id },
                  r.id,
                  r.id === health?.replica_id ? <span className="console-mark">{t("system.health.thisReplica")}</span> : null,
                  undefined,
                  1,
                ),
              ),
            )}
          {teams &&
            group(
              { kind: "teams" },
              t("system.health.configuredTeams"),
              teamList.length,
              attention > 0 ? (
                <span className="console-mark console-mark-warn">{t("system.health.notWrittenCount", { count: attention })}</span>
              ) : null,
              teamList.map((team) =>
                leaf(
                  { kind: "team", name: team.name },
                  team.name,
                  teamNeedsAttention(team) ? (
                    <span className="console-mark console-mark-warn">{teamStatusLabel(team.status, t)}</span>
                  ) : null,
                  undefined,
                  1,
                ),
              ),
            )}
          {removed > 0 &&
            leaf(
              { kind: "removed" },
              t("system.health.removed"),
              <span className="console-mark console-mark-warn">{t("system.health.stillNamed")}</span>,
              <span className="etree-count">{removed}</span>,
            )}
        </ul>
      </div>
    </div>
  );

  let detail: ReactNode;
  switch (selected.kind) {
    case "server":
      detail = <ServerDetail health={health} err={healthErr} authoring={authoring} />;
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
      const team = teamList.find((x) => x.name === selected.name);
      detail = team ? <TeamDetail team={team} /> : null;
      break;
    }
    case "removed":
      detail = <RemovedDetail teams={teams} />;
      break;
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.health.title")}</h2>
        <span className="settings-muted">{t("system.health.subtitle")}</span>
      </div>
      <Splitter
        className="console-split"
        defaultLeftWidth={260}
        minLeftWidth={200}
        minRightWidth={420}
        storageKey="loomcycle.split.health"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("system.health.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

const AUTHOR_KEYS: Record<string, "system.health.code.by.tenant_operator" | "system.health.code.by.member" | "system.health.code.by.run"> = {
  tenant_operator: "system.health.code.by.tenant_operator",
  member: "system.health.code.by.member",
  run: "system.health.code.by.run",
};

// CodeAuthoringSection says who may store new code on this server, why, and
// which stored code no operator is known to have written (RFC JF).
export function CodeAuthoringSection({ authoring }: { authoring: CodeAuthoring }) {
  const t = useSystemT();
  const unvouched = authoring.definitions.unvouched;
  return (
    <>
      <div className="console-section-label">{t("system.health.code.title")}</div>
      <p className="settings-help">
        <code>{authoring.value}</code>: {t(`system.health.code.who.${authoring.value}`)}{" "}
        {authoring.explicit ? t("system.health.code.explicit") : t("system.health.code.byDefault")}
      </p>
      {authoring.open_for_several && <div className="settings-warning">{t("system.health.code.open")}</div>}
      <p className="settings-help">
        {t("system.health.code.stored", { total: authoring.definitions.total, unvouched: unvouched.length })}
      </p>
      {unvouched.length > 0 && (
        <ul className="health-warnings">
          {unvouched.map((d) => (
            <li key={d.def_id}>
              <code>{`${d.tenant_id ? `${d.tenant_id}: ` : ""}${d.family}/${d.name} v${d.version}`}</code>{" "}
              {t(AUTHOR_KEYS[d.author] ?? "system.health.code.by.unknown")}
            </li>
          ))}
        </ul>
      )}
    </>
  );
}

function ServerDetail({ health, err, authoring }: { health: HealthResponse | null; err: string | null; authoring: CodeAuthoring | null }) {
  const t = useSystemT();
  const warnings = health?.warnings ?? [];
  const bundle = health?.ui_bundle;
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.health.title") }, { label: t("system.health.server") }]} />
      <div className="console-detail-body">
        {err && <div className="settings-error">{err}</div>}
        {health ? (
          <MetaGrid
            rows={[
              [
                t("system.health.meta.status"),
                <span key="s" className={"status-pill status-" + (health.ok ? "ok" : "warn")}>
                  {health.ok ? t("system.health.ok") : t("system.health.degraded")}
                </span>,
              ],
              [t("system.health.meta.version"), health.version ? <code key="v">{health.version}</code> : t("system.health.unknown")],
              [t("system.health.meta.commit"), health.commit ? <code key="c">{health.commit}</code> : null],
              [t("system.health.meta.built"), health.built || null],
              [t("system.health.meta.uptime"), health.uptime_seconds !== undefined ? formatUptime(health.uptime_seconds, t) : null],
              [t("system.health.meta.replica"), health.replica_id ? <code key="r">{health.replica_id}</code> : null],
              [
                t("system.health.meta.metrics"),
                health.metrics_enabled === undefined ? null : health.metrics_enabled ? t("system.health.on") : t("system.health.off"),
              ],
              [
                t("system.health.meta.webUi"),
                bundle
                  ? [
                      bundle.source,
                      bundle.ui_version,
                      bundle.fallback_reason ? t("system.health.fellBack", { reason: bundle.fallback_reason }) : "",
                    ]
                      .filter(Boolean)
                      .join(" · ")
                  : null,
              ],
              [t("system.health.meta.uiApiLevel"), health.ui_api_level !== undefined ? String(health.ui_api_level) : null],
            ]}
          />
        ) : (
          !err && <p className="settings-muted">{t("system.common.loading")}</p>
        )}
        {warnings.length > 0 && (
          <>
            <div className="console-section-label">{t("system.health.warnings")}</div>
            <div className="settings-warning">
              <ul className="health-warnings">
                {warnings.map((w) => (
                  <li key={w}>{w}</li>
                ))}
              </ul>
            </div>
          </>
        )}
        {authoring && <CodeAuthoringSection authoring={authoring} />}
        <div className="console-section-label">{t("system.health.deeperChecks")}</div>
        <p className="settings-help">
          {t.rich("system.health.deeperChecksHelp", {
            health: <code>{/* i18n-allow: doctor check name */}health</code>,
            doctor: <code>{/* i18n-allow: command name */}doctor</code>,
            command: <code>{/* i18n-allow: CLI command */}loomcycle doctor</code>,
          })}
        </p>
      </div>
    </div>
  );
}

function ReplicasDetail({ replicas, self, onOpen }: { replicas: HealthReplica[]; self?: string; onOpen: (id: string) => void }) {
  const t = useSystemT();
  const now = new Date();
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.health.title") }, { label: t("system.health.replicas") }]} />
      <div className="console-detail-body">
        <table className="settings-table health-table">
          <thead>
            <tr>
              <th>{t("system.health.meta.replica")}</th>
              <th>{t("system.health.meta.host")}</th>
              <th>{t("system.health.meta.version")}</th>
              <th>{t("system.health.meta.lastHeartbeat")}</th>
            </tr>
          </thead>
          <tbody>
            {replicas.map((r) => (
              <tr key={r.id} onClick={() => onOpen(r.id)}>
                <td>
                  <code>{r.id}</code>
                  {r.id === self && <span className="console-mark"> {t("system.health.thisReplica")}</span>}
                </td>
                <td>{r.hostname}</td>
                <td>
                  <code>{r.version}</code>
                </td>
                <td>{heartbeatAge(r.last_heartbeat_at, now, t)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}

function ReplicaDetail({ replica, self }: { replica: HealthReplica; self?: string }) {
  const t = useSystemT();
  const fmt = useFormat();
  const now = new Date();
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.health.title") }, { label: t("system.health.replicas") }, { label: replica.id }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("system.health.meta.replica"), <code key="i">{replica.id}</code>],
            [t("system.health.meta.serving"), replica.id === self ? t("system.health.servingThisPage") : null],
            [t("system.health.meta.host"), replica.hostname],
            [t("system.health.meta.version"), <code key="v">{replica.version}</code>],
            [t("system.health.meta.started"), fmt.dateTime(replica.started_at)],
            [t("system.health.meta.heartbeat"), heartbeatAge(replica.last_heartbeat_at, now, t)],
          ]}
        />
      </div>
    </div>
  );
}

function TeamsDetail({ teams, onOpen }: { teams: ConfigTeamsResponse | null; onOpen: (name: string) => void }) {
  const t = useSystemT();
  const fmt = useFormat();
  const list = teams?.teams ?? [];
  const n = teamCounts(list);
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.health.title") }, { label: t("system.health.configuredTeams") }]} />
      <div className="console-detail-body">
        {teams?.reconcile_error && <div className="settings-error">{teams.reconcile_error}</div>}
        <MetaGrid
          rows={[
            [t("system.health.meta.teams"), fmt.number(list.length)],
            [t("system.health.teamStatus.written"), list.length ? fmt.number(n.written) : null],
            [t("system.health.teamStatus.conflict"), n.conflict ? fmt.number(n.conflict) : null],
            [t("system.health.teamStatus.not_written"), n.not_written ? fmt.number(n.not_written) : null],
            [
              t("system.health.meta.writtenAt"),
              list.length === 0
                ? null
                : teams?.reconciled_at
                  ? fmt.dateTime(teams.reconciled_at)
                  : t("system.health.onAnotherReplica"),
            ],
          ]}
        />
        {list.length === 0 ? (
          <p className="settings-muted">{t("system.health.noTeams")}</p>
        ) : (
          <table className="settings-table health-table">
            <tbody>
              {list.map((team) => (
                <tr key={team.name} onClick={() => onOpen(team.name)}>
                  <td>
                    <code>{team.name}</code>
                  </td>
                  <td>
                    <span className={"status-pill status-" + (team.status === "written" ? "ok" : "warn")}>
                      {teamStatusLabel(team.status, t)}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        <div className="console-section-label">{t("system.health.about")}</div>
        <p className="settings-help">
          {t.rich("system.health.teamsAbout", {
            teams: <code>{/* i18n-allow: config key */}teams:</code>,
            link: <Link to="/teams">{t("system.health.teamsLink")}</Link>,
          })}
        </p>
      </div>
    </div>
  );
}

function TeamDetail({ team }: { team: ConfigTeamsResponse["teams"][number] }) {
  const t = useSystemT();
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("system.health.title") }, { label: t("system.health.configuredTeams") }, { label: team.name }]}
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [
              t("system.health.meta.status"),
              <span key="s">
                <span className={"status-pill status-" + (team.status === "written" ? "ok" : "warn")}>
                  {teamStatusLabel(team.status, t)}
                </span>{" "}
                <span className="settings-muted">{teamStatusText(team.status, t)}</span>
              </span>,
            ],
            [t("system.health.meta.activeDef"), team.active_def_id ? <code key="d">{team.active_def_id}</code> : null],
            [t("system.health.meta.detail"), team.detail || null],
          ]}
        />
        {team.status === "conflict" && (
          <p className="settings-help">{t("system.health.conflictHelp")}</p>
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
  const t = useSystemT();
  const config = teams?.deprecations?.config ?? [];
  const runs = teams?.deprecations?.runs ?? [];
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.health.title") }, { label: t("system.health.removed") }]} />
      <div className="console-detail-body">
        <p className="settings-help">
          {t.rich("system.health.removedHelp", { doc: <code>{/* i18n-allow: file path */}docs/MIGRATING-FROM-BASH.md</code> })}
        </p>
        {config.length > 0 && (
          <>
            <div className="console-section-label">{t("system.health.inConfig")}</div>
            <ul className="deprecations-config">
              {config.map((line) => (
                <li key={line}>{line}</li>
              ))}
            </ul>
          </>
        )}
        {runs.length > 0 && (
          <>
            <div className="console-section-label">{t("system.health.namedByRuns")}</div>
            <table className="settings-table deprecations-runs">
              <tbody>
                {runs.map((r) => (
                  <tr key={r.kind + ":" + r.name}>
                    <td>
                      <code>{r.name}</code>
                    </td>
                    <td>{r.kind}</td>
                    <td>{t("system.health.runCount", { count: r.count })}</td>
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
