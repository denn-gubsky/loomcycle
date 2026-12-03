import type { EphemeralVolumeEntry, LibraryEntry, PersistentVolumeEntry } from "../../api";

// The Volumes page's model, as pure functions: its sections, the row keys, which
// agents bind a volume, and the refusal text — tested without a page.

export type VolumeSection = "static" | "dynamic" | "ephemeral";

export const SECTIONS: { id: VolumeSection; label: string; about: string }[] = [
  {
    id: "static",
    label: "static",
    about: "Operator yaml: the shared bind floor every tenant sees. Read-only here; change the yaml and restart.",
  },
  {
    id: "dynamic",
    label: "dynamic",
    about: "This tenant's own volumes, provisioned inside the dynamic root. Delete unmaps (the files stay); Purge deletes the directory tree.",
  },
  {
    id: "ephemeral",
    label: "ephemeral",
    about: "Live, run-scoped volumes: created mid-run, inherited by sub-agents, purged when the run completes. Read-only here.",
  },
];

// VolumeItem is one row of the list, persistent or ephemeral.
export type VolumeItem =
  | { section: "static" | "dynamic"; key: string; name: string; v: PersistentVolumeEntry }
  | { section: "ephemeral"; key: string; name: string; v: EphemeralVolumeEntry };

export function toItems(persistent: PersistentVolumeEntry[], ephemeral: EphemeralVolumeEntry[]): VolumeItem[] {
  const byName = <T extends { name: string }>(a: T, b: T) => a.name.localeCompare(b.name);
  return [
    ...[...persistent].sort(byName).map(
      (v): VolumeItem => ({ section: v.source === "static" ? "static" : "dynamic", key: `${v.source}:${v.name}`, name: v.name, v }),
    ),
    ...[...ephemeral].sort(byName).map(
      (v): VolumeItem => ({ section: "ephemeral", key: `ephemeral:${v.root_run_id}:${v.name}`, name: v.name, v }),
    ),
  ];
}

export function matchesName(it: VolumeItem, q: string): boolean {
  const t = q.trim().toLowerCase();
  if (t === "") return true;
  return it.name.toLowerCase().includes(t) || (it.v.path ?? "").toLowerCase().includes(t);
}

// deriveBindings maps each agent name to the volume names it binds, read from the
// agent's static_definition.volumes (the library endpoint surfaces it). Agents
// with no bindings are left out. Only static-config agents are seen: a
// runtime-created agent that binds a volume is not, so "bound by" is a hint.
export function deriveBindings(entries: LibraryEntry[]): Record<string, string[]> {
  const out: Record<string, string[]> = {};
  for (const e of entries) {
    const def = e.static_definition;
    if (def && typeof def === "object" && "volumes" in def) {
      const vols = (def as { volumes?: unknown }).volumes;
      if (Array.isArray(vols)) {
        const names = vols.filter((v): v is string => typeof v === "string");
        if (names.length > 0) out[e.name] = names;
      }
    }
  }
  return out;
}

// boundBy inverts deriveBindings: a volume name to the agents that bind it, sorted.
export function boundBy(bindings: Record<string, string[]>): Record<string, string[]> {
  const out: Record<string, string[]> = {};
  for (const [agent, vols] of Object.entries(bindings)) {
    for (const v of vols) (out[v] ??= []).push(agent);
  }
  for (const k of Object.keys(out)) out[k]!.sort();
  return out;
}

// liftRefusal extracts the human-readable text from the substrate's
// {"code":"tool_refused","error":"…"} 422 envelope surfaced in a thrown Error.
export function liftRefusal(e: unknown): string {
  const msg = e instanceof Error ? e.message : String(e);
  const match = msg.match(/"error":"([^"]+)"/);
  return match && match[1] ? match[1] : msg;
}
