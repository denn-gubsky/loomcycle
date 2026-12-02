import { useCallback, useEffect, useMemo, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { Agent, listAgents } from "../api";
import { useFocusTenant, useRunsUserId } from "../components/Layout";
import AgentsTreePanel, { type StatusFilter } from "../components/AgentsTreePanel";
import RunDetail from "../components/RunDetail";
import { buildTree } from "../components/AgentsTree";
import { breadcrumbAncestors, paneRunId, selectedRowKey, type RunSelection } from "../lib/runLineage";
import Splitter from "../components/Splitter";
import { PaneRail, usePersistedFlag } from "../components/console/parts";

// AgentsView is the v0.8.20 split-view replacement for the
// sequential RunList → AgentDetail navigation. Two side-by-side
// panels:
//
//   LEFT  — agents tree + filter toolbar (was the whole RunList)
//   RIGHT — selected agent's transcript + status (was AgentDetail)
//
// Selection lives in the URL so reloads and deep-links work: `?run=`
// names one run; `?agent=` (older links, and rows with no run id)
// names an agent, which every run of that agent shares. The tree's
// onSelect callback rewrites the param via useSearchParams — no
// React Router navigate (avoids history-stack spam during quick
// sibling clicks).

// Poll cadence matches the previous RunList behaviour. Will become
// SSE/WebSocket-driven when the v0.8.x global-events feed lands.
const REFRESH_MS = 3_000;

export default function AgentsView() {
  const userId = useRunsUserId();
  // Super-admin tenant-focus; "" = the caller's own scope. Threaded into
  // the run listing so an admin's tenant switcher narrows the runs view.
  const focusTenant = useFocusTenant();
  const [agents, setAgents] = useState<Agent[]>([]);
  const [filter, setFilter] = useState<StatusFilter>("running");
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [searchParams, setSearchParams] = useSearchParams();
  const selectedRunId = searchParams.get("run") ?? undefined;
  const selectedAgentId = searchParams.get("agent") ?? undefined;
  const hasSelection = Boolean(selectedRunId || selectedAgentId);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.runs.collapsed.tree");

  // Polling + filter-race fix lifted from RunList. Clearing the
  // agents list synchronously on filter change is the bug fix from
  // commit 1; it lives here now that state moved up.
  useEffect(() => {
    if (!userId) {
      setAgents([]);
      return;
    }
    setAgents([]);
    setErr(null);
    let cancelled = false;
    const fetchOnce = async () => {
      try {
        setLoading(true);
        const status = filter === "all" ? undefined : filter;
        const resp = await listAgents(userId, status, focusTenant || undefined);
        if (!cancelled) {
          setAgents(resp.agents ?? []);
          setErr(null);
        }
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      } finally {
        if (!cancelled) setLoading(false);
      }
    };
    fetchOnce();
    const t = setInterval(fetchOnce, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [userId, filter, focusTenant]);

  const tree = useMemo(() => buildTree(agents), [agents]);

  // The selected row's key in the tree (see selectedRowKey), and its
  // ancestor chain for the breadcrumbs.
  const selectedKey = useMemo(
    () => selectedRowKey(agents, selectedRunId, selectedAgentId),
    [agents, selectedRunId, selectedAgentId],
  );
  const ancestors = useMemo(() => breadcrumbAncestors(agents, selectedKey), [agents, selectedKey]);
  const detailRunId = useMemo(
    () => paneRunId(agents, selectedRunId, selectedAgentId),
    [agents, selectedRunId, selectedAgentId],
  );

  const setSelected = useCallback(
    (sel: RunSelection) => {
      const next = new URLSearchParams(searchParams);
      // One of the two params, never both: a stale ?agent= beside a
      // new ?run= would outlive the selection it named.
      if (sel.runId) {
        next.set("run", sel.runId);
        next.delete("agent");
      } else {
        next.set("agent", sel.agentId);
        next.delete("run");
      }
      // Replace history so back-button doesn't accumulate one
      // entry per sibling click.
      setSearchParams(next, { replace: true });
    },
    [searchParams, setSearchParams],
  );

  const onFilterChange = useCallback((f: StatusFilter) => {
    setFilter(f);
  }, []);

  if (!userId) {
    // A link to ONE run (?run= or ?agent=, e.g. "Draft saved — review it") still shows
    // that run: the list needs a user, the run itself does not.
    return (
      <div>
        <div className="empty">
          <p>Enter a <code>user_id</code> in the top bar to see runs.</p>
        </div>
        {hasSelection && (
          <RunDetail agents={[]} runId={detailRunId} agentId={selectedAgentId} onSelect={setSelected} />

        )}
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Runs</h2>
        <span className="settings-muted">every run for {userId}, child runs under the run that started them</span>
      </div>
      <Splitter
        className="console-split agents-view"
        defaultLeftWidth={380}
        minLeftWidth={240}
        minRightWidth={380}
        storageKey="loomcycle.split.agents"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="run list" onExpand={() => setTreeHidden(false)} />}
      >
        <AgentsTreePanel
          agents={agents}
          tree={tree}
          filter={filter}
          loading={loading}
          err={err}
          userId={userId}
          onFilterChange={onFilterChange}
          selectedId={selectedKey}
          onSelect={setSelected}
          onCollapse={() => setTreeHidden(true)}
        />
        <div className="console-pane run-pane">
          {hasSelection ? (
            <RunDetail
              agents={agents}
              selectedKey={selectedKey}
              runId={detailRunId}
              agentId={selectedAgentId}
              ancestors={ancestors}
              onSelect={setSelected}
            />
          ) : (
            <div className="console-detail-body">
              <p className="settings-help">
                Select a run on the left to see its transcript, the memory and channels it used, and the questions
                it asked. Pick a status above the list to see other runs; running runs refresh every few seconds.
              </p>
            </div>
          )}
        </div>
      </Splitter>
    </div>
  );
}
