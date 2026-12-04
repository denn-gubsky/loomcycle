import type { Agent } from "../api";
import AgentsTree, { type TreeNode } from "./AgentsTree";
import type { RunSelection } from "../lib/runLineage";
import { CollapseButton } from "./console/parts";
import { statusText, useRunsT } from "../i18n/runs";

// AgentsTreePanel is the left side of the split agents view: a console toolbar
// (a status filter, the count and refreshing indicator, collapse) on top and the
// scrollable run tree below.
//
// Pure presentation — the parent (<AgentsView>) owns the agents
// list, filter state, polling, and the bug-fix-on-filter-change
// clear logic. This component just renders.

// "configured" = drafts: runs created but not started.
// "queued" = runs accepted but waiting for a run slot.
export type StatusFilter = "all" | "configured" | "queued" | "running" | "completed" | "failed" | "cancelled" | "rejected";

export const STATUS_FILTERS: StatusFilter[] = [
  "running", "queued", "configured", "completed", "failed", "cancelled", "rejected", "all",
];

export interface AgentsTreePanelProps {
  agents: Agent[];
  tree: TreeNode[];
  filter: StatusFilter;
  loading: boolean;
  err: string | null;
  userId: string;
  onFilterChange: (f: StatusFilter) => void;
  // A row key (rowKey): the selected run's id, or an agent id for a
  // row that carries no run id.
  selectedId?: string;
  onSelect?: (sel: RunSelection) => void;
}

export default function AgentsTreePanel({
  agents,
  tree,
  filter,
  loading,
  err,
  userId,
  onFilterChange,
  selectedId,
  onSelect,
  onCollapse,
}: AgentsTreePanelProps & { onCollapse?: () => void }) {
  const t = useRunsT();
  return (
    <div className="console-pane agents-tree-panel">
      <div className="console-toolbar">
        <label className="runs-filter">
          <select value={filter} onChange={(e) => onFilterChange(e.target.value as StatusFilter)} aria-label={t("runs.tree.filter")}>
            {STATUS_FILTERS.map((s) => (
              <option key={s} value={s}>
                {statusText(t, s)}
              </option>
            ))}
          </select>
        </label>
        <span className="console-tree-count">
          {t("runs.tree.count", { count: agents.length })}
          {loading ? ` · ${t("runs.common.refreshing")}` : ""}
        </span>
        <div className="console-toolbar-actions">{onCollapse && <CollapseButton label={t("runs.common.runList")} onClick={onCollapse} />}</div>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <div className="console-tree-box">
        {tree.length === 0 && !loading ? (
          <p className="console-tree-note">
            {filter === "all"
              ? t("runs.tree.empty", { user: userId })
              : t("runs.tree.emptyStatus", { status: statusText(t, filter), user: userId })}
          </p>
        ) : (
          <AgentsTree tree={tree} selectedId={selectedId} onSelect={onSelect} />
        )}
      </div>
    </div>
  );
}
