import type { DefNameSummary, DefRow, SubstrateKind } from "../../api";
import type { IntegrationKind } from "../../components/IntegrationEditModal";

// The Integrations page's model, as pure functions: the five families it lists,
// which one an address opens, and which version of an integration the detail
// pane shows first — tested without a page.

export type FamilyKey = "webhooks" | "a2a-server-cards" | "a2a-agents" | "memory-backends" | "document-sources";

export interface Family {
  key: FamilyKey;
  label: string;
  // The edit modal's kind and the substrate the family's defs live in.
  kind: IntegrationKind;
  substrate: SubstrateKind;
  noun: string;
  about: string;
}

export const FAMILIES: Family[] = [
  {
    key: "webhooks",
    label: "webhooks",
    kind: "webhook",
    substrate: "webhookdef",
    noun: "Webhook",
    about: "Inbound HTTP endpoints: each verified delivery starts a run, publishes to a channel, or wakes a team.",
  },
  {
    key: "a2a-server-cards",
    label: "A2A server cards",
    kind: "a2a-server-card",
    substrate: "a2aservercarddef",
    noun: "A2A Server Card",
    about: "What this runtime exposes to A2A peers: the agents it serves and how callers authenticate.",
  },
  {
    key: "a2a-agents",
    label: "A2A agents",
    kind: "a2a-agent",
    substrate: "a2aagentdef",
    noun: "A2A Agent",
    about: "Remote A2A peers agents here can call, with their card, endpoint and credentials.",
  },
  {
    key: "memory-backends",
    label: "memory backends",
    kind: "memory-backend",
    substrate: "memorybackenddef",
    noun: "Memory Backend",
    about: "Pluggable memory backends: where the Memory tool keeps and recalls memories when not in the runtime's own store.",
  },
  {
    key: "document-sources",
    label: "document sources",
    kind: "document-source",
    substrate: "documentsourcedef",
    noun: "Document Source",
    about: "Remote document stores, registered by name, whose documents agents can read.",
  },
];

// familyFromPath: /integrations/<key> opens that family's section; anything else
// (the bare /integrations) opens none.
export function familyFromPath(pathname: string): FamilyKey | undefined {
  const m = /\/integrations\/([^/?#]+)/.exec(pathname);
  return FAMILIES.find((f) => f.key === m?.[1])?.key;
}

// IntegrationEntry is one name of a family. A multi-tenant listing returns one
// summary per (name, tenant), so an entry is keyed on both.
export interface IntegrationEntry extends DefNameSummary {
  family: FamilyKey;
  key: string;
}

export function toEntries(family: FamilyKey, names: DefNameSummary[] | undefined): IntegrationEntry[] {
  return (names ?? [])
    .map((n) => ({ ...n, family, key: `${family}:${n.tenant_id ?? ""}:${n.name}` }))
    .sort((a, b) => a.name.localeCompare(b.name) || (a.tenant_id ?? "").localeCompare(b.tenant_id ?? ""));
}

export function matchesName(e: IntegrationEntry, q: string): boolean {
  const t = q.trim().toLowerCase();
  return t === "" || e.name.toLowerCase().includes(t);
}

// newestFirst orders an integration's versions for the versions list.
export function newestFirst(rows: DefRow[]): DefRow[] {
  return [...rows].sort((a, b) => b.version - a.version);
}

// shownVersion is the version the detail pane opens on: the active one when
// there is one (what is in force), else the newest not retired, else the newest.
export function shownVersion(rows: DefRow[], activeDefID?: string): DefRow | undefined {
  if (rows.length === 0) return undefined;
  const active = activeDefID ? rows.find((r) => r.def_id === activeDefID) : undefined;
  if (active) return active;
  const sorted = newestFirst(rows);
  return sorted.find((r) => !r.retired) ?? sorted[0];
}
