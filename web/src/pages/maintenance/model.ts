import type { MemoryOrphanGroup, MemoryOrphanReport } from "../../api";

// The Maintenance page's arithmetic, kept out of the view so it is tested on its own.

// The tree's selection: every stranded row, or one (scope, scope_id) group.
export type RepairTarget = { kind: "all" } | { kind: "group"; scope: string; scopeId: string };

export function targetKey(t: RepairTarget): string {
  return t.kind === "all" ? "all" : `${t.scope}/${t.scopeId}`;
}

export function groupLabel(g: Pick<MemoryOrphanGroup, "scope" | "scope_id">): string {
  return `${g.scope} / ${g.scope_id}`;
}

// movable is what an apply would write: a collision (the target already holds a
// row for the same scope, scope_id and key) is never moved.
export function movable(rows: number, collisions: number): number {
  return Math.max(0, rows - collisions);
}

// sharedScopeId lists the other groups an apply narrowed to g's scope_id also
// moves: the server narrows by scope_id alone, whatever the scope.
export function sharedScopeId(groups: MemoryOrphanGroup[], g: MemoryOrphanGroup): MemoryOrphanGroup[] {
  return groups.filter((o) => o.scope_id === g.scope_id && o.scope !== g.scope);
}

// What an apply on the selection covers: its rows and collisions, the
// scope_ids to send (none for every row), and the groups it takes along.
export interface Selection {
  rows: number;
  collisions: number;
  scopeIds?: string[];
  alsoMoves: MemoryOrphanGroup[];
}

export function selectionOf(report: MemoryOrphanReport, t: RepairTarget): Selection | null {
  const groups = report.groups ?? [];
  if (t.kind === "all") return { rows: report.orphaned, collisions: report.collisions, alsoMoves: [] };
  const g = groups.find((x) => x.scope === t.scope && x.scope_id === t.scopeId);
  if (!g) return null;
  const also = sharedScopeId(groups, g);
  return {
    rows: g.rows + also.reduce((n, o) => n + o.rows, 0),
    collisions: g.collisions + also.reduce((n, o) => n + o.collisions, 0),
    scopeIds: [g.scope_id],
    alsoMoves: also,
  };
}

// distinctScopeIds counts the scope_ids stranded: more than one may mean more
// than one owner, which moving every row to one tenant would get wrong.
export function distinctScopeIds(groups: MemoryOrphanGroup[]): number {
  return new Set(groups.map((g) => g.scope_id)).size;
}

export function plural(n: number, one: string, many = `${one}s`): string {
  return `${n.toLocaleString()} ${n === 1 ? one : many}`;
}
