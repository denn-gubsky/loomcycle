import type { ChunkRow, ClusterOverall, ClusterOverlap, TaxonomyDraftParts } from "../api";

// The taxonomy studio's model of a draft (RFC HU P6): the document op=cluster
// writes at /taxonomies/.drafts/<name>, assembled from three reads — the
// hierarchy (query_chunks), each chunk's fields and body (export_md's metadata
// comments) and each cluster's members (the taxonomy_draft_clusters side table).
// Pure functions, so the page and its tests share them.

/** A cluster of a draft: one chunk with a `key` field. */
export interface DraftCluster {
  id: string;
  /** The parent cluster's chunk id; "" for a level-1 cluster. */
  parentId: string;
  title: string;
  key: string;
  level: number;
  size: number;
  stability?: number;
  spread?: number;
  terms: string[];
  overlap: ClusterOverlap[];
  /** Members in none of its children (the fields' count). */
  loose: number;
  /** The action cluster_edit last recorded on it. */
  edited?: string;
  meaning?: string;
  exemplars: { documentId: string; title: string }[];
  /** Member document ids, from the side table. */
  members: string[];
  children: DraftCluster[];
}

export interface TaxonomyDraft {
  path: string;
  documentId: string;
  lens: string;
  lensVersion?: number;
  overall?: ClusterOverall;
  /** Level-1 clusters, in the draft's order. */
  clusters: DraftCluster[];
  byId: Map<string, DraftCluster>;
  /** The deepest level the draft holds (0 when it holds no cluster). */
  levels: number;
  /** Documents in no level-1 cluster (the root's (loose) chunk). */
  loose: number;
  membersError?: string;
}

interface ChunkMeta {
  fields: Record<string, unknown>;
  body: string;
}

const HEADING = /^#{1,6} /;
const META = /^<!-- loom: (.*) -->$/;

/** Each chunk's fields and body, by chunk id, from an export_md with metadata. */
export function parseExportMeta(markdown: string): Map<string, ChunkMeta> {
  const out = new Map<string, ChunkMeta>();
  const lines = markdown.split("\n");
  let current: { id: string; meta: ChunkMeta; body: string[] } | null = null;
  const flush = () => {
    if (current) out.set(current.id, { ...current.meta, body: current.body.join("\n").trim() });
  };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    // A chunk starts at a heading followed by its metadata comment; a heading
    // inside a body has no comment after it and stays body text.
    const m = HEADING.test(line) ? META.exec(lines[i + 1] ?? "") : null;
    if (m) {
      flush();
      let meta: { id?: string; fields?: unknown } = {};
      try {
        meta = JSON.parse(m[1]);
      } catch {
        meta = {};
      }
      const fields = meta.fields && typeof meta.fields === "object" ? (meta.fields as Record<string, unknown>) : {};
      current = meta.id ? { id: meta.id, meta: { fields, body: "" }, body: [] } : null;
      i++;
      continue;
    }
    if (line.startsWith("<!-- loom-edges:")) {
      flush();
      current = null;
      continue;
    }
    current?.body.push(line);
  }
  flush();
  return out;
}

const EXEMPLAR = /\[([^\]]*)\]\(loom:doc\/([A-Za-z0-9_-]+)[^)]*\)/g;

/** The exemplar links op=cluster writes into a cluster's body. */
export function parseExemplars(body: string): { documentId: string; title: string }[] {
  return [...body.matchAll(EXEMPLAR)].map((m) => ({ documentId: m[2], title: m[1] }));
}

/** A side-table member list: ["id", …] or [{id, margin}, …], as JSON text or parsed. */
export function parseMembers(raw: unknown): string[] {
  let v = raw;
  if (typeof v === "string") {
    try {
      v = JSON.parse(v);
    } catch {
      return [];
    }
  }
  if (!Array.isArray(v)) return [];
  const ids: string[] = [];
  for (const m of v) {
    if (typeof m === "string") ids.push(m);
    else if (m && typeof m === "object" && typeof (m as { id?: unknown }).id === "string") ids.push((m as { id: string }).id);
  }
  return ids;
}

const num = (v: unknown): number | undefined => (typeof v === "number" && Number.isFinite(v) ? v : undefined);

/** Assemble a draft from its parts. */
export function buildTaxonomyDraft(path: string, parts: TaxonomyDraftParts): TaxonomyDraft {
  const meta = parseExportMeta(parts.markdown);
  const rows = [...parts.chunks].sort((a, b) => a.position - b.position);
  const root = rows.find((r) => !r.parent_id);
  const rootFields = (root && meta.get(root.id)?.fields) || {};
  const byId = new Map<string, DraftCluster>();
  const isCluster = (r: ChunkRow) => typeof meta.get(r.id)?.fields.key === "string";

  for (const r of rows) {
    if (!isCluster(r)) continue;
    const m = meta.get(r.id)!;
    const f = m.fields;
    byId.set(r.id, {
      id: r.id,
      parentId: r.parent_id && r.parent_id !== root?.id ? r.parent_id : "",
      title: r.title,
      key: String(f.key),
      level: num(f.level) ?? 1,
      size: num(f.size) ?? 0,
      stability: num(f.stability),
      spread: num(f.spread),
      terms: Array.isArray(f.terms) ? f.terms.filter((t): t is string => typeof t === "string") : [],
      overlap: Array.isArray(f.overlap) ? (f.overlap as ClusterOverlap[]) : [],
      loose: num(f.loose) ?? 0,
      edited: typeof f.edited === "string" ? f.edited : undefined,
      meaning: typeof f.meaning === "string" ? f.meaning : undefined,
      exemplars: parseExemplars(m.body),
      members: parseMembers(parts.members[r.id]),
      children: [],
    });
  }
  const clusters: DraftCluster[] = [];
  for (const r of rows) {
    const c = byId.get(r.id);
    if (!c) continue;
    const parent = c.parentId ? byId.get(c.parentId) : undefined;
    if (parent) parent.children.push(c);
    else clusters.push(c);
  }
  let levels = 0;
  byId.forEach((c) => (levels = Math.max(levels, c.level)));
  const rootLoose = rows.find((r) => r.parent_id === root?.id && !isCluster(r));
  return {
    path,
    documentId: parts.documentId,
    lens: typeof rootFields.lens === "string" ? rootFields.lens : "",
    lensVersion: num(rootFields.lens_version),
    overall: rootFields.overall && typeof rootFields.overall === "object" ? (rootFields.overall as ClusterOverall) : undefined,
    clusters,
    byId,
    levels,
    loose: (rootLoose && num(meta.get(rootLoose.id)?.fields.size)) ?? 0,
    membersError: parts.membersError,
  };
}

/** Each member document → the key of its cluster at `level` (colourBy). A
 *  document in no cluster of that level is left out, so the map dims it. */
export function colourByLevel(draft: TaxonomyDraft, level: number): Record<string, string> {
  const out: Record<string, string> = {};
  draft.byId.forEach((c) => {
    if (c.level !== level) return;
    for (const id of c.members) out[id] = c.key;
  });
  return out;
}

const MAX_CONTEXT_CLUSTERS = 120;
const MAX_CONTEXT_DOCUMENTS = 50;

/** The studio agent's `[context]` block: the draft, its lens, a compact capped
 *  outline and the operator's selection. The agent treats it as data. */
export function studioContext(
  draft: TaxonomyDraft | null,
  selection: { documents: string[]; clusters: string[] },
): string {
  const lines = ["[context]"];
  if (!draft) {
    lines.push("no draft is open");
  } else {
    lines.push(`draft=${draft.path} document_id=${draft.documentId} lens=${draft.lens}`);
    lines.push("", "draft outline (cluster id · key · name · size · level):");
    let n = 0;
    const walk = (c: DraftCluster, depth: number) => {
      if (n >= MAX_CONTEXT_CLUSTERS) return;
      n++;
      lines.push(`${"  ".repeat(depth)}- [${c.id}] ${c.key} · ${c.title || "(untitled)"} · ${c.size} · ${c.level}`);
      c.children.forEach((ch) => walk(ch, depth + 1));
    };
    draft.clusters.forEach((c) => walk(c, 0));
    // An empty outline read as "nothing to say" to a model, which then
    // credited this draft with another draft's figures; say it outright.
    if (draft.clusters.length === 0) {
      lines.push(`  (none: this draft has no clusters; all ${draft.loose} documents are loose)`);
    }
    if (draft.byId.size > n) lines.push(`  … (${draft.byId.size} clusters in all; read the draft for the rest)`);
  }
  if (selection.clusters.length > 0) lines.push("", `selected clusters: ${selection.clusters.join(", ")}`);
  if (selection.documents.length > 0) {
    const shown = selection.documents.slice(0, MAX_CONTEXT_DOCUMENTS);
    const more = selection.documents.length - shown.length;
    lines.push("", `selected documents: ${shown.join(", ")}${more > 0 ? ` (and ${more} more)` : ""}`);
  }
  lines.push("[/context]");
  return lines.join("\n");
}
