import type { Agent } from "../api";
import AgentsTree, { type TreeNode } from "./AgentsTree";
import type { RunSelection } from "../lib/runLineage";
import { CollapseButton } from "./console/parts";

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
  return (
    <div className="console-pane agents-tree-panel">
      <div className="console-toolbar">
        <label className="runs-filter">
          <select value={filter} onChange={(e) => onFilterChange(e.target.value as StatusFilter)} aria-label="Show runs with this status">
            {STATUS_FILTERS.map((s) => (
              <option key={s} value={s}>
                {s === "all" ? "all runs" : s}
              </option>
            ))}
          </select>
        </label>
        <span className="console-tree-count">
          {agents.length} run{agents.length === 1 ? "" : "s"}
          {loading ? " · refreshing…" : ""}
        </span>
        <div className="console-toolbar-actions">{onCollapse && <CollapseButton label="run list" onClick={onCollapse} />}</div>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <div className="console-tree-box">
        {tree.length === 0 && !loading ? (
          <p className="console-tree-note">
            no {filter === "all" ? "" : `${filter} `}runs for {userId}
          </p>
        ) : (
          <AgentsTree tree={tree} selectedId={selectedId} onSelect={onSelect} />
        )}
      </div>
    </div>
  );
}
