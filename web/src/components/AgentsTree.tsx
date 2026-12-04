import { useCallback, useEffect, useState, type CSSProperties } from "react";
import { Link } from "react-router-dom";
import { useFormat } from "@loomcycle/i18n";
import { formattersFor } from "@loomcycle/i18n/catalog";
import type { Agent } from "../api";
import { englishRunsT, shortAgo, statusText, useRunsT, type RunsT } from "../i18n/runs";
import { awaitedChildrenOf, rowKey, runRowHref, selectionOf, type RunSelection } from "../lib/runLineage";

// AgentsTree renders the parent → children agent hierarchy as a
// nested <ul>. A caret button on each row toggles whether the
// children subtree is rendered. The row's agent-name affordance
// either navigates to /agents?run=:id (standalone) or fires onSelect
// (split-view; commit 5).
//
// Expand state lives in a single Map<row key, boolean> owned by
// the tree (not per-node) so a render-time effect can expand
// ancestors of a selected node centrally, and a future
// "collapse all" / "expand all" toolbar gets a single setter to
// flip. Default-expanded: missing key OR true is "expanded";
// only an explicit `false` collapses. This preserves the v0.8.19
// behaviour of "everything visible on first render".

export interface TreeNode {
  agent: Agent;
  children: TreeNode[];
}

// buildTree groups runs into parent → children. A run hangs under the
// run named by its parent_run_id when that run is in the result set:
// an agent id is reused by every run of that agent, so parent_agent_id
// alone can put a child under the wrong run of its parent. Rows that
// carry no parent_run_id (written before the server recorded it) fall
// back to parent_agent_id. A run whose parent is not in the current
// result set (e.g. filtered out by the status query) is top-level — a
// named parent run that is absent is not replaced by another run of
// the same agent.
export function buildTree(agents: Agent[]): TreeNode[] {
  const nodes = agents.map((a) => ({ agent: a, children: [] as TreeNode[] }));
  const byRunId = new Map<string, TreeNode>();
  const byId = new Map<string, TreeNode>();
  nodes.forEach((n) => {
    if (n.agent.run_id) byRunId.set(n.agent.run_id, n);
    byId.set(n.agent.agent_id, n);
  });
  const roots: TreeNode[] = [];
  nodes.forEach((node) => {
    const a = node.agent;
    const parent = a.parent_run_id
      ? byRunId.get(a.parent_run_id)
      : a.parent_agent_id
        ? byId.get(a.parent_agent_id)
        : undefined;
    if (parent && parent !== node) {
      parent.children.push(node);
    } else {
      roots.push(node);
    }
  });
  // Sort by started_at desc at every level so newest run is first.
  const sortRecursive = (nodes: TreeNode[]) => {
    nodes.sort((a, b) => b.agent.started_at.localeCompare(a.agent.started_at));
    nodes.forEach((n) => sortRecursive(n.children));
  };
  sortRecursive(roots);
  return roots;
}

// relativeTime is a row's short age ("5s ago"), or past a day its date and
// time in the page's locale (dateTime).
export function relativeTime(iso: string, t: RunsT, dateTime: (d: string) => string): string {
  const at = new Date(iso).getTime();
  if (!Number.isFinite(at)) return iso;
  return shortAgo(t, Date.now() - at) ?? dateTime(iso);
}

export interface AgentsTreeProps {
  tree: TreeNode[];
  // Optional selection highlight + click callback. When onSelect
  // is set, clicking the row fires the callback (split-view).
  // When omitted, the row navigates via <Link to=/agents?run=/>
  // (standalone tree usage). selectedId is a row key (rowKey): the
  // run id, or the agent id for a row that carries no run id.
  selectedId?: string;
  onSelect?: (sel: RunSelection) => void;
}

export default function AgentsTree({ tree, selectedId, onSelect }: AgentsTreeProps) {
  const t = useRunsT();
  const fmt = useFormat();
  const [expandedMap, setExpandedMap] = useState<Map<string, boolean>>(() => new Map());
  // Clone the Map on every write so React picks up the change via
  // reference inequality — Maps are reference-compared like all
  // objects, but their internals aren't.
  const setExpanded = useCallback((id: string, expanded: boolean) => {
    setExpandedMap((prev) => {
      const next = new Map(prev);
      next.set(id, expanded);
      return next;
    });
  }, []);

  // Auto-expand the ancestors of the currently-selected node so a
  // deep-link reload doesn't leave the selection buried under a
  // collapsed parent. Uses the tree itself as the lookup (each node
  // is reachable via DFS), so the path is the one buildTree hung the
  // row under.
  useEffect(() => {
    if (!selectedId) return;
    const parentIds = collectAncestorIds(tree, selectedId);
    if (parentIds.length === 0) return;
    setExpandedMap((prev) => {
      let mutated = false;
      const next = new Map(prev);
      for (const id of parentIds) {
        if (next.get(id) === false) {
          next.set(id, true);
          mutated = true;
        }
      }
      return mutated ? next : prev;
    });
  }, [tree, selectedId]);

  return (
    <ul className="tree">
      {tree.map((node) => (
        <AgentsTreeNode
          key={rowKey(node.agent)}
          node={node}
          depth={0}
          expandedMap={expandedMap}
          setExpanded={setExpanded}
          selectedId={selectedId}
          onSelect={onSelect}
          t={t}
          dateTime={fmt.dateTime}
        />
      ))}
    </ul>
  );
}

// collectAncestorIds walks the tree to find the node whose row key
// is selectedId and returns the row key of every node on the path
// from root down to (but not including) that node. Empty if not
// found.
export function collectAncestorIds(roots: TreeNode[], selectedId: string): string[] {
  const path: string[] = [];
  const walk = (nodes: TreeNode[], parents: string[]): boolean => {
    for (const n of nodes) {
      if (rowKey(n.agent) === selectedId) {
        path.push(...parents);
        return true;
      }
      if (walk(n.children, [...parents, rowKey(n.agent)])) return true;
    }
    return false;
  };
  walk(roots, []);
  return path;
}

interface NodeProps {
  node: TreeNode;
  depth: number;
  expandedMap: Map<string, boolean>;
  setExpanded: (id: string, expanded: boolean) => void;
  selectedId?: string;
  onSelect?: (sel: RunSelection) => void;
  // The page's translator and date format, handed down from AgentsTree so a
  // row stays hook-free; English when omitted.
  t?: RunsT;
  dateTime?: (d: string) => string;
}

const englishDateTime = (d: string) => formattersFor("en").dateTime(d);

// Exported for tests: it holds no state of its own, so a test can
// render it with a given expand map or call it for its handlers.
export function AgentsTreeNode({
  node,
  depth,
  expandedMap,
  setExpanded,
  selectedId,
  onSelect,
  t = englishRunsT,
  dateTime = englishDateTime,
}: NodeProps) {
  const a = node.agent;
  const key = rowKey(a);
  const hasChildren = node.children.length > 0;
  // Default-expanded: only an explicit `false` collapses.
  const expanded = expandedMap.get(key) !== false;
  const isSelected = selectedId === key;
  const waitingOn = awaitedChildrenOf(a);
  const status = statusText(t, a.status);
  const title = [
    a.agent || t("runs.common.unknownAgent"),
    status,
    a.usage?.model,
    a.replica_id ? t("runs.row.on", { replica: a.replica_id }) : "",
    t("runs.row.run", { id: a.run_id || a.agent_id }),
    a.error ? t("runs.row.error", { error: a.error }) : "",
  ]
    .filter(Boolean)
    .join(" — ");
  return (
    <li
      className={`node depth-${depth} status-${a.status} ${awaitClass(a.awaited_state, a.status)} ${isSelected ? "selected" : ""}`}
      aria-selected={isSelected}
    >
      <div className="row run-row" style={{ "--run-depth": depth } as CSSProperties} title={title}>
        <button
          type="button"
          className="tree-caret"
          aria-label={expanded ? t("runs.row.collapse") : t("runs.row.expand")}
          aria-expanded={hasChildren ? expanded : undefined}
          disabled={!hasChildren}
          onClick={(e) => {
            // Don't bubble to the row — the name selects; the caret is the only
            // expand/collapse control.
            e.stopPropagation();
            if (hasChildren) setExpanded(key, !expanded);
          }}
        >
          {hasChildren && (
            <svg width="10" height="10" viewBox="0 0 10 10" aria-hidden="true" focusable="false">
              <path d="M3.5 2l3 3-3 3" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
            </svg>
          )}
        </button>
        <span className={`run-dot run-dot-${a.status}`} role="img" aria-label={status} title={status} />
        {onSelect ? (
          <button type="button" className="agent-link" onClick={() => onSelect(selectionOf(a))}>
            {a.agent || t("runs.common.unknownAgent")}
          </button>
        ) : (
          <Link to={runRowHref(selectionOf(a))} className="agent-link">
            {a.agent || t("runs.common.unknownAgent")}
          </Link>
        )}
        <span className="run-marks">
          {a.interactive && (
            <span className="pill-interactive" title={t("runs.row.interactive.title")}>
              {t("runs.row.interactive")}
            </span>
          )}
          {a.resident && (
            <span className="pill-resident" title={t("runs.row.resident.title")}>
              {t("runs.row.resident")}
              {a.resident_state ? ` · ${a.resident_state}` : ""}
            </span>
          )}
          {waitingOn && (
            <span
              className="pill-awaiting-children"
              title={t("runs.row.waiting.title")}
            >
              {childCount(waitingOn, t)}
            </span>
          )}
          {a.status === "running" && a.awaited_state === "channel" && (
            <span className="console-mark console-mark-warn" title={t("runs.row.channel.title")}>
              {t("runs.row.channel")}
            </span>
          )}
          {a.status === "running" && a.awaited_state === "interrupted" && (
            <span className="console-mark console-mark-warn" title={t("runs.row.asking.title")}>
              {t("runs.row.asking")}
            </span>
          )}
          {a.error && (
            <span className="error-flag" title={a.error}>
              {t("runs.row.errorFlag")}
            </span>
          )}
        </span>
        <span className="time">{relativeTime(a.started_at, t, dateTime)}</span>
      </div>
      {hasChildren && expanded && (
        <ul className="children">
          {node.children.map((c) => (
            <AgentsTreeNode
              key={rowKey(c.agent)}
              node={c}
              depth={depth + 1}
              expandedMap={expandedMap}
              setExpanded={setExpanded}
              selectedId={selectedId}
              onSelect={onSelect}
              t={t}
              dateTime={dateTime}
            />
          ))}
        </ul>
      )}
    </li>
  );
}

// childCount says how many background children a row waits for: "waiting for
// 2 children".
export function childCount(w: { runIds: string[]; more: number }, t: RunsT = englishRunsT): string {
  return t("runs.row.waiting", { count: w.runIds.length + w.more });
}

// awaitClass maps a row to one of three tint classes. Only the
// channel / interrupted states have a tint of their own; every other
// running row — a review hold included — falls through to
// await-running (so the
// whole running-status set is visually distinguishable in the
// tree). Terminal rows (completed / failed / cancelled) return no
// extra class — they keep the existing status-* styling.
function awaitClass(state: Agent["awaited_state"] | undefined, status: Agent["status"]): string {
  if (state === "channel") return "await-channel";
  if (state === "interrupted") return "await-interrupted";
  if (status === "running") return "await-running";
  return "";
}
