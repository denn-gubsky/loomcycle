import type { ChannelDescriptor } from "../../api";

// The Channels page's list, as pure functions: which section a channel sits in and
// what the name filter keeps — tested without a page.

export type ChannelSection = "runtime" | "yaml" | "system" | "orphan" | "documents";

export const DOCUMENT_FEED_SOURCE = "document";

// SECTIONS in the order the list draws them. Document change feeds come last and
// start closed: there is one per document ever edited, and they are nothing an
// operator publishes to or awaits.
export const SECTIONS: { id: ChannelSection; label: string; title: string; closed?: boolean }[] = [
  { id: "runtime", label: "runtime", title: "Created at runtime: editable and deletable here" },
  { id: "yaml", label: "yaml", title: "Declared in the operator yaml: change the yaml and restart" },
  { id: "system", label: "system", title: "_system/* channels the runtime itself publishes to" },
  { id: "orphan", label: "orphan", title: "Messages kept for a channel nothing declares any more" },
  { id: "documents", label: "document feeds", title: "One change feed per edited document", closed: true },
];

// sectionOf: a document's change feed under "document feeds", a _system/* channel
// under "system" whatever declares it, then by where the channel is declared.
export function sectionOf(c: ChannelDescriptor): ChannelSection {
  if (c.source === DOCUMENT_FEED_SOURCE) return "documents";
  if (c.name.startsWith("_system/")) return "system";
  if (c.source === "runtime") return "runtime";
  if (c.source === "yaml") return "yaml";
  return "orphan";
}

export function matchesName(c: ChannelDescriptor, q: string): boolean {
  const t = q.trim().toLowerCase();
  return t === "" || c.name.toLowerCase().includes(t) || (c.description ?? "").toLowerCase().includes(t);
}

// groupChannels sorts the channels the filter keeps into their sections, by name.
export function groupChannels(channels: ChannelDescriptor[], q: string): Record<ChannelSection, ChannelDescriptor[]> {
  const out: Record<ChannelSection, ChannelDescriptor[]> = { runtime: [], yaml: [], system: [], orphan: [], documents: [] };
  for (const c of channels) if (matchesName(c, q)) out[sectionOf(c)].push(c);
  for (const k of Object.keys(out) as ChannelSection[]) out[k].sort((a, b) => a.name.localeCompare(b.name));
  return out;
}

// editable: only a channel created at runtime is changed or deleted from the page;
// a yaml one is changed in the yaml.
export function editable(c: ChannelDescriptor): boolean {
  return c.source === "runtime";
}
