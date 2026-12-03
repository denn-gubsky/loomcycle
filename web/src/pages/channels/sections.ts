import type { ChannelDescriptor } from "../../api";

// The Channels page's list, as pure functions: which section a channel sits in and
// what the name filter keeps — tested without a page.

export type ChannelSection = "runtime" | "yaml" | "workspace" | "system" | "orphan" | "documents";

export const DOCUMENT_FEED_SOURCE = "document";
export const WORKSPACE_SOURCE = "workspace";

// SECTIONS in the order the list draws them. Document change feeds come last and
// start closed: there is one per document ever edited, and they are nothing an
// operator publishes to or awaits.
export const SECTIONS: { id: ChannelSection; label: string; title: string; closed?: boolean }[] = [
  { id: "runtime", label: "runtime", title: "Created at runtime: editable and deletable here" },
  { id: "yaml", label: "yaml", title: "Declared in the operator yaml: change the yaml and restart" },
  {
    id: "workspace",
    label: "workspaces",
    title: "Declared by a workspace for its run and its application: read-only here",
  },
  { id: "system", label: "system", title: "_system/* channels the runtime itself publishes to" },
  { id: "orphan", label: "orphan", title: "Messages kept for a channel nothing declares any more" },
  { id: "documents", label: "document feeds", title: "One change feed per edited document", closed: true },
];

// sectionOf: a document's change feed under "document feeds", a workspace's own
// channel under "workspaces", a _system/* channel under "system" whatever declares
// it, then by where the channel is declared.
export function sectionOf(c: ChannelDescriptor): ChannelSection {
  if (c.source === DOCUMENT_FEED_SOURCE) return "documents";
  if (c.source === WORKSPACE_SOURCE) return "workspace";
  if (c.name.startsWith("_system/")) return "system";
  if (c.source === "runtime") return "runtime";
  if (c.source === "yaml") return "yaml";
  return "orphan";
}

// displayName is how a channel reads in the list: a workspace's own channel by
// the name its agent uses, @<workspace>/<channel>; any other by its name.
export function displayName(c: ChannelDescriptor): string {
  return c.workspace ? `@${c.workspace.name}/${c.workspace.channel}` : c.name;
}

export function matchesName(c: ChannelDescriptor, q: string): boolean {
  const t = q.trim().toLowerCase();
  return (
    t === "" ||
    c.name.toLowerCase().includes(t) ||
    displayName(c).toLowerCase().includes(t) ||
    (c.description ?? "").toLowerCase().includes(t)
  );
}

// groupChannels sorts the channels the filter keeps into their sections, by name.
export function groupChannels(channels: ChannelDescriptor[], q: string): Record<ChannelSection, ChannelDescriptor[]> {
  const out: Record<ChannelSection, ChannelDescriptor[]> = {
    runtime: [],
    yaml: [],
    workspace: [],
    system: [],
    orphan: [],
    documents: [],
  };
  for (const c of channels) if (matchesName(c, q)) out[sectionOf(c)].push(c);
  for (const k of Object.keys(out) as ChannelSection[]) out[k].sort((a, b) => a.name.localeCompare(b.name));
  return out;
}

// WorkspaceGroup is one workspace's channels in the "workspaces" section.
export interface WorkspaceGroup {
  id: string;
  // The workspace's name, and its tenant when the listing names one.
  label: string;
  title: string;
  channels: ChannelDescriptor[];
}

// groupWorkspaces splits the "workspaces" section by workspace, by label then id:
// its declared channels by name, then _runtime. Two workspaces of one name (two
// runs each open one) are told apart by their id.
export function groupWorkspaces(channels: ChannelDescriptor[]): WorkspaceGroup[] {
  const byID = new Map<string, WorkspaceGroup>();
  for (const c of channels) {
    const w = c.workspace;
    if (!w) continue;
    let g = byID.get(w.id);
    if (!g) {
      g = {
        id: w.id,
        label: w.tenant_id ? `${w.tenant_id} / ${w.name}` : w.name,
        title: [`workspace ${w.name}`, `id ${w.id}`, w.tenant_id && `tenant ${w.tenant_id}`, w.state, w.owner_run_id && `run ${w.owner_run_id}`]
          .filter(Boolean)
          .join(" — "),
        channels: [],
      };
      byID.set(w.id, g);
    }
    g.channels.push(c);
  }
  const groups = [...byID.values()];
  const seen = new Map<string, number>();
  for (const g of groups) seen.set(g.label, (seen.get(g.label) ?? 0) + 1);
  for (const g of groups) {
    if ((seen.get(g.label) ?? 0) > 1) g.label = `${g.label} (${g.id})`;
    g.channels.sort((a, b) => {
      const ar = a.workspace?.from === "runtime" ? 1 : 0;
      const br = b.workspace?.from === "runtime" ? 1 : 0;
      return ar - br || displayName(a).localeCompare(displayName(b));
    });
  }
  return groups.sort((a, b) => a.label.localeCompare(b.label) || a.id.localeCompare(b.id));
}

// readOnly: a workspace's own channel is its run's and its application's; the
// page shows it and never publishes, awaits or releases on it.
export function readOnly(c: ChannelDescriptor): boolean {
  return c.source === WORKSPACE_SOURCE;
}

// editable: only a channel created at runtime is changed or deleted from the page;
// a yaml one is changed in the yaml.
export function editable(c: ChannelDescriptor): boolean {
  return c.source === "runtime";
}
