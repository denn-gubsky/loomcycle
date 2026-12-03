import type { DefRow } from "../types";
import { useLibT } from "../i18n/text";

// LineageTree renders an entry's versions, parent → child, as a compact tree in
// the Library's detail pane: one line per version (v3, the static base) with its
// marks (active, effective, retired, bootstrapped) and short def id. A row only
// selects the version the pane shows; the actions on it sit in the pane's header.

export interface LineageNode {
  row: DefRow;
  children: LineageNode[];
}

// buildLineageTree groups rows into parent → child nodes via
// parent_def_id. Roots are rows whose parent_def_id is empty OR
// missing from the input set (defensive against partial pages).
// Returned roots are sorted by version ASC so v1 sits at the top.
export function buildLineageTree(rows: DefRow[]): LineageNode[] {
  const byID = new Map<string, LineageNode>();
  rows.forEach((r) => byID.set(r.def_id, { row: r, children: [] }));
  const roots: LineageNode[] = [];
  rows.forEach((r) => {
    const node = byID.get(r.def_id)!;
    if (r.parent_def_id && byID.has(r.parent_def_id)) {
      byID.get(r.parent_def_id)!.children.push(node);
    } else {
      roots.push(node);
    }
  });
  const sortByVersionAsc = (nodes: LineageNode[]) => {
    nodes.sort((a, b) => a.row.version - b.row.version);
    nodes.forEach((n) => sortByVersionAsc(n.children));
  };
  sortByVersionAsc(roots);
  return roots;
}

export interface LineageTreeProps {
  tree: LineageNode[];
  // activeDefID — the row stored in the *_def_active overlay ("active ★").
  // effectiveDefID — the row a run resolves to when NO dynamic version is active
  // (the static base; "effective"). selectedDefID — the version shown.
  activeDefID?: string;
  effectiveDefID?: string;
  selectedDefID?: string;
  onSelect?: (defID: string) => void;
}

export default function LineageTree({ tree, activeDefID, effectiveDefID, selectedDefID, onSelect }: LineageTreeProps) {
  const t = useLibT();
  const rows: { node: LineageNode; depth: number }[] = [];
  const walk = (nodes: LineageNode[], depth: number) => {
    for (const n of nodes) {
      rows.push({ node: n, depth });
      walk(n.children, depth + 1);
    }
  };
  walk(tree, 0);
  return (
    <ul className="lib-versions" role="listbox" aria-label={t("lineage.versionsLabel")}>
      {rows.map(({ node, depth }) => {
        const row = node.row;
        const isStatic = row.version === 0 && row.def_id.startsWith("static:");
        const isSelected = row.def_id === selectedDefID;
        return (
          <li key={row.def_id} role="option" aria-selected={isSelected}>
            <button
              type="button"
              className={`lib-version${isSelected ? " selected" : ""}${row.retired ? " retired" : ""}`}
              style={{ paddingLeft: `${8 + depth * 14}px` }}
              onClick={() => onSelect?.(row.def_id)}
              title={row.def_id}
            >
              {depth > 0 && <span className="lib-version-branch" aria-hidden="true">└</span>}
              <span className="lib-version-n">{isStatic ? t("lineage.static") : `v${row.version}`}</span>
              {row.def_id === activeDefID && <span className="def-chip def-chip-active">{t("lineage.active")}</span>}
              {isStatic && !!effectiveDefID && row.def_id === effectiveDefID && (
                <span className="def-chip def-chip-effective" title={t("lineage.effectiveTitle")}>
                  {t("lineage.effective")}
                </span>
              )}
              {row.retired && <span className="def-chip def-chip-retired">{t("lineage.retired")}</span>}
              {row.bootstrapped_from_static && <span className="def-chip def-chip-bootstrap">{t("lineage.bootstrapped")}</span>}
              <span className="lib-version-id">{isStatic ? t("lineage.fromYaml") : shortDefID(row.def_id)}</span>
              {row.created_at && <span className="lib-version-when">{row.created_at.slice(0, 10)}</span>}
            </button>
          </li>
        );
      })}
    </ul>
  );
}

function shortDefID(defID: string): string {
  // def_<24hex> → def_xxxxxxxx (8 chars after prefix); the full id is the
  // row's title.
  if (defID.length <= 12) return defID;
  return defID.slice(0, 12) + "…";
}
