import type { BrowseScope } from "../types";
import { RequestError, type AssetFetch } from "./createClient";

// The taxonomy navigator's wire shapes (RFC HU): the tenant ontology's concept
// schemes, read from GET /v1/_ontology, and one level of a scheme's concept tree
// with the documents placed directly under a concept, read from
// GET /v1/_ontology/schemes/tree.

/** The node that names the documents a scheme places under no concept. */
export const UNPLACED = "(unplaced)";

/** A live concept scheme the picker offers. */
export interface TaxonomyScheme {
  name: string;
  meaning?: string;
}

/** What the picker can offer: nothing while the ontology is unconfirmed. */
export interface TaxonomySchemes {
  confirmed: boolean;
  schemes: TaxonomyScheme[];
}

export interface SchemeTreeRequest {
  scheme: string;
  /** A concept's chunk id or tag, or UNPLACED; omitted for the top level. */
  node?: string;
  after?: string;
  limit?: number;
  includeProposed?: boolean;
}

export interface SchemeTreeConcept {
  chunk_id: string;
  tag: string;
  name: string;
  /** Documents in the whole subtree. */
  members: number;
  /** Documents placed on this concept itself. */
  direct_members: number;
  has_children: boolean;
  retired?: boolean;
}

export interface SchemeTreePlacement {
  status: "asserted" | "proposed";
  method: string;
  confidence?: number;
}

export interface SchemeTreeDocument {
  document_id: string;
  title: string;
  type?: string;
  path?: string;
  brief?: string;
  placement?: SchemeTreePlacement;
  /** Other concepts of the scheme this document is also placed under. */
  also?: string[];
}

export interface SchemeTreePage {
  scheme: {
    name: string;
    chunk_id: string;
    domain?: string;
    origin?: string;
    members: number;
    unplaced: number;
  };
  node?: {
    chunk_id?: string;
    tag: string;
    name: string;
    members: number;
    direct_members: number;
  };
  children: SchemeTreeConcept[];
  documents: SchemeTreeDocument[];
  next_cursor?: string;
}

// The ontology response fields the picker reads. The rest of GET /v1/_ontology
// (terms, concepts, grammars) is left untyped here.
interface OntologyAnswer {
  confirmed?: boolean;
  schemes?: { name?: string; meaning?: string; entry_status?: string }[] | null;
}

/** schemesFromOntology keeps the schemes a reader may browse: none while the
 *  ontology is unconfirmed (nothing in it is in force), and no retired one. */
export function schemesFromOntology(answer: unknown): TaxonomySchemes {
  const o = (answer && typeof answer === "object" ? answer : {}) as OntologyAnswer;
  const confirmed = o.confirmed === true;
  if (!confirmed) return { confirmed, schemes: [] };
  const schemes: TaxonomyScheme[] = [];
  for (const s of o.schemes ?? []) {
    if (!s?.name || s.entry_status === "retired") continue;
    schemes.push(s.meaning ? { name: s.name, meaning: s.meaning } : { name: s.name });
  }
  return { confirmed, schemes };
}

function tenantQuery(q: URLSearchParams, browse?: BrowseScope) {
  // The ontology is the tenant's: a subject browse has no say in it, only the
  // operator's tenant focus does.
  if (browse?.tenant) q.set("tenant", browse.tenant);
}

export function ontologyPath(browse?: BrowseScope): string {
  const q = new URLSearchParams();
  tenantQuery(q, browse);
  const s = q.toString();
  return s ? `/v1/_ontology?${s}` : "/v1/_ontology";
}

export function schemeTreePath(req: SchemeTreeRequest, browse?: BrowseScope): string {
  const q = new URLSearchParams({ scheme: req.scheme });
  if (req.node) q.set("node", req.node);
  if (req.after) q.set("after", req.after);
  if (req.limit !== undefined) q.set("limit", String(req.limit));
  // Absent means asserted placements only, so false is never sent.
  if (req.includeProposed) q.set("include_proposed", "true");
  tenantQuery(q, browse);
  return `/v1/_ontology/schemes/tree?${q.toString()}`;
}

/** jsonGetFrom turns the connection's raw GET into a JSON read that rejects a
 *  refusal with a RequestError carrying the status and the server's code. */
export function jsonGetFrom(get: AssetFetch): (path: string) => Promise<unknown> {
  return async (path) => {
    const resp = await get(path);
    const text = await resp.text();
    let parsed: unknown = undefined;
    try {
      parsed = text ? JSON.parse(text) : undefined;
    } catch {
      // not JSON: the status line is the message below
    }
    if (!resp.ok) {
      const o = parsed && typeof parsed === "object" ? (parsed as { error?: unknown; code?: unknown }) : {};
      const msg = typeof o.error === "string" && o.error ? o.error : `${resp.status} ${resp.statusText}`.trim();
      throw new RequestError(msg, resp.status, typeof o.code === "string" ? o.code : undefined);
    }
    return parsed;
  };
}

/** appendPage adds a following page to what is shown. Rows already shown are not
 *  repeated, so a cursor that pages children, documents or both reads right. */
export function appendPage(prev: SchemeTreePage, next: SchemeTreePage): SchemeTreePage {
  const seenC = new Set(prev.children.map((c) => c.chunk_id));
  const seenD = new Set(prev.documents.map((d) => d.document_id));
  return {
    ...next,
    node: next.node ?? prev.node,
    children: [...prev.children, ...(next.children ?? []).filter((c) => !seenC.has(c.chunk_id))],
    documents: [...prev.documents, ...(next.documents ?? []).filter((d) => !seenD.has(d.document_id))],
  };
}

/** normalizePage gives a page its lists even when the server left them out. */
export function normalizePage(p: SchemeTreePage): SchemeTreePage {
  return { ...p, children: p.children ?? [], documents: p.documents ?? [] };
}
