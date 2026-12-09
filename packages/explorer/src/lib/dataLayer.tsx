import { createContext, useContext, type ReactNode } from "react";
import type { LoomcycleClient, DocumentToolInput } from "@loomcycle/client";
import type {
  AcceptClassificationAnswer,
  Annotation,
  AnnotationEdit,
  Backlink,
  BrowseScope,
  CanvasDoc,
  ChunkDetail,
  ChunkRevision,
  ChunkRow,
  ClassifyAnswer,
  ClassifyWrite,
  DocEdge,
  DocScope,
  PathEntry,
  StatementStatus,
  PathScope,
  RelatedChunk,
  UnlinkedMention,
} from "../types";
import type { DocSummary, DocumentMeta } from "./colorScheme";
import type { AssetFetch, JsonPost } from "./createClient";
import type { RulingCounts, RulingRequest } from "./ruling";
import { entityTypeNames } from "./subjectType";
import { transferInput, type TransferRequest, type TransferResult } from "./transfer";
import { setAnnotationInput } from "./annotation";
import {
  jsonGetFrom,
  ontologyPath,
  schemeTreePath,
  schemesFromOntology,
  type SchemeTreePage,
  type SchemeTreeRequest,
  type TaxonomySchemes,
} from "./taxonomy";
import {
  errorMessageFromBody,
  filenameFromContentDisposition,
  type DocumentExportOptions,
  type RenderFormat,
} from "./download";

// ChunkPatch is the subset of chunk fields update_chunk accepts. `fields` is
// unknown (arbitrary typed JSON the chunk carries); a blank/absent value leaves
// the existing fields untouched (the caller only sends what changed).
export interface ChunkPatch {
  body?: string;
  fields?: unknown;
  title?: string;
  status?: string;
  type?: string;
  // tags (RFC BS) replace-set the chunk's whole tag set when present ([] clears);
  // the editor always sends the parsed set, so it is authoritative for what shows.
  tags?: string[];
}

// DocRulingFilter is the review queue filter a document's bulk ruling sends:
// the statements filed from that document.
export interface DocRulingFilter {
  from_document_id: string;
}

// DocRulingAnswer is a bulk ruling's answer (POST /v1/_statements/rule): the
// counts runRuling reads, and on a dry run a sample and a breakdown.
export interface DocRulingAnswer extends RulingCounts {
  sample?: DocEdge[] | null;
  breakdown?: { kind: string; method: string; count: number }[] | null;
}

// DocRevertAnswer is a ruling's undo (POST /v1/_statements/revert).
export interface DocRevertAnswer {
  ruling_id: string;
  reverted: number;
  changed: number;
}

// PathLsPage selects one page of an `ls`: `limit` bounds it (the runtime clamps
// it to 5000), `cursor` is a previous page's next_cursor, passed back verbatim.
//
// withCounts and filters are RFC HA's, for a one-level listing only: counts add
// `documents` to the entries; filters keep only what leads to a matching
// document, and the runtime echoes what it applied as `filters` on the answer.
// A runtime before RFC HA ignores both — the answer then carries no echo.
export interface PathLsPage {
  limit?: number;
  cursor?: string;
  withCounts?: boolean;
  filters?: PathLsFilters;
}

// PathLsFilters are the filters of a one-level ls (RFC HA), as on the wire:
// `name_contains` matches a document's Path name or title, ignoring case;
// `type` takes in its subtypes; `status` is exact.
export interface PathLsFilters {
  name_contains?: string;
  type?: string;
  status?: string;
}

// DocEdgesPage is one get_edges page: truncated + next_cursor are present only
// when more edges follow.
export interface DocEdgesPage {
  edges: DocEdge[];
  truncated?: boolean;
  next_cursor?: string;
}

export interface PathLsResult {
  path: string;
  entries: PathEntry[];
  truncated?: boolean;
  next_cursor?: string;
  // RFC HA: the filters a filtered listing applied (its echo), and the
  // subtypes a `type` filter took in.
  filters?: PathLsFilters;
  type_expanded_to?: string[];
}

// ExplorerDataLayer is the narrow data contract the Path / Document components
// need — the ten off-run reads/writes the browser makes. Decoupling behind this
// interface lets a host inject the default client-backed implementation
// (dataLayerFromClient), or a custom one (e.g. a cookie-authed same-origin
// fetcher) without the components importing any global api module. Every method
// takes an optional `browse` (RFC AS browse-by-subject) threaded to the runtime.
export interface ExplorerDataLayer {
  // pathLs lists one directory (or, recursive, a whole subtree, flat). The
  // runtime pages every listing (default 500 entries, max 5000): a clipped page
  // reports truncated + next_cursor, and passing that back as `page.cursor`
  // continues it. A custom data layer that returns neither reads as complete.
  pathLs(
    path: string,
    scope: PathScope,
    recursive: boolean,
    browse?: BrowseScope,
    page?: PathLsPage,
  ): Promise<PathLsResult>;
  // pathIsStored reports whether a path has its own dirent (false: an implicit
  // directory, one that exists only through its descendants). A one-level ls
  // reports both as plain `directory` entries, so this is the only way to tell
  // them apart. Optional: without it the detail pane omits its "stored" row.
  pathIsStored?(path: string, scope: PathScope, browse?: BrowseScope): Promise<boolean>;
  // documentPath answers "where is this document in the Path tree" — the reverse
  // of a dirent, which the runtime has no index for (a dirent names a document;
  // a document does not know its names). It lets the tree follow a document that
  // was opened by id, i.e. reached through a reference. undefined = no dirent
  // found: the document is still readable by id. Optional — without it the tree
  // only follows documents in directories it has already listed.
  documentPath?(
    documentId: string,
    scope: PathScope,
    browse?: BrowseScope,
  ): Promise<string | undefined>;
  pathMkdir(
    path: string,
    scope: PathScope,
    browse?: BrowseScope,
  ): Promise<unknown>;
  pathMv(
    from: string,
    to: string,
    scope: PathScope,
    browse?: BrowseScope,
  ): Promise<unknown>;
  pathRm(
    path: string,
    scope: PathScope,
    recursive: boolean,
    browse?: BrowseScope,
  ): Promise<unknown>;
  documentCreate(
    title: string,
    path: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{
    document_id: string;
    root_chunk_id?: string;
    title?: string;
    path?: string;
  }>;
  documentDelete(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<unknown>;
  // documentsTransfer copies or moves documents into another scope (the
  // Document tool's copy_documents / move_documents), dry run or real.
  // Optional: a data layer without it hides the explorer's copy / move action.
  documentsTransfer?(req: TransferRequest, browse?: BrowseScope): Promise<TransferResult>;
  documentGet(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<DocumentMeta>;
  // documentsSummary returns per-document display metadata (type/status + RFC BN
  // color settings) for a set of ids and/or a Path subtree — the Path tree's
  // one-call coloring source (dirents carry only a document_id).
  documentsSummary(
    opts: { documentIds?: string[]; underPath?: string },
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ documents: DocSummary[] }>;
  documentQueryChunks(
    documentId: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ chunks: ChunkRow[] }>;
  documentGetChunk(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<ChunkDetail>;
  // documentCreateChunk creates a new chunk under a parent (RFC BO authoring).
  // afterId (RFC BP) inserts the new chunk immediately after that sibling
  // (server insert-and-shift); when set it overrides parentId.
  documentCreateChunk(
    documentId: string,
    parentId: string,
    patch: ChunkPatch,
    scope: DocScope,
    browse?: BrowseScope,
    afterId?: string,
  ): Promise<ChunkDetail>;
  // documentReorderChunk moves a chunk up/down within its level (RFC BP).
  documentReorderChunk(
    id: string,
    direction: "up" | "down",
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<unknown>;
  // documentDeleteChunk deletes a chunk + its subtree (RFC BP; existing
  // delete_chunk op — cascades, refuses the document root).
  documentDeleteChunk(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<unknown>;
  // documentSetAsset attaches an image's base64 bytes to a chunk (→ type=image,
  // served by GET /v1/_document/asset/{id}). RFC BO.
  documentSetAsset(
    chunkId: string,
    mediaType: string,
    dataBase64: string,
    filename: string | undefined,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<ChunkDetail>;
  // documentGetEdges returns one page of the cross-reference edges touching a
  // document (RFC BN P4) — the References list + relationship graph source. The
  // runtime pages them (500 a page, ordered by kind): a clipped page reports
  // truncated + next_cursor, and passing that back as `page.after` continues it.
  // loadDocumentEdges follows the pages. A custom data layer that returns
  // neither reads as complete.
  documentGetEdges(
    documentId: string,
    scope: DocScope,
    browse?: BrowseScope,
    page?: { after?: string },
  ): Promise<DocEdgesPage>;
  // RFC FN statement ops. Optional, like pathIsStored, so a custom data layer
  // written before them still satisfies the interface: without get_edge the
  // viewer only shows the evidence preview the listing carries, and without both
  // rulings it shows a proposal's status but no Accept / Reject.
  //
  // documentGetEdge returns one statement with ALL its evidence rows.
  documentGetEdge?(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ statement: DocEdge }>;
  // documentAcceptStatement / documentRejectStatement are the operator's ruling on
  // a proposed statement. The runtime accepts them only from the off-run operator
  // plane (this console), never from an agent inside a run; a refusal rejects the
  // promise with the runtime's error text. A rejection needs a reason.
  documentAcceptStatement?(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
    reason?: string,
  ): Promise<{ id: string; status: StatementStatus }>;
  documentRejectStatement?(
    id: string,
    reason: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ id: string; status: StatementStatus }>;
  // documentListStatements is the review queue: statements in a status
  // (the runtime defaults to "proposed"), paged by `after` = a previous page's
  // next_cursor.
  documentListStatements?(
    scope: DocScope,
    browse?: BrowseScope,
    opts?: { status?: StatementStatus; kind?: string; limit?: number; after?: string },
  ): Promise<{ statements: DocEdge[]; truncated?: boolean; next_cursor?: string }>;
  // RFC FS bulk rulings. Optional, like the single rulings: without
  // documentRuleStatements the Connections panel offers no bulk Accept / Reject,
  // and without documentRevertRuling no undo of one.
  //
  // documentRuleStatements is POST /v1/_statements/rule: a dry run unless
  // `dry_run` is false, and a real call must carry the dry run's `matched` as
  // `expect_count` (runRuling does both). `req.scope` is the review scope, and
  // with the user scope `req.scope_id` the subject whose documents (an
  // operator may name another; a member is refused). `browse.tenant` is an
  // admin's tenant focus. A refusal rejects with an error carrying the
  // server's `code` (queue_changed, forbidden, …).
  documentRuleStatements?(
    req: RulingRequest<DocRulingFilter>,
    browse?: BrowseScope,
  ): Promise<DocRulingAnswer>;
  // documentRevertRuling is POST /v1/_statements/revert: each statement the
  // ruling ruled and nothing changed since goes back to its earlier status.
  // With the user scope, browse.scopeId names the subject, as for the ruling.
  documentRevertRuling?(
    rulingId: string,
    scope: "tenant" | "user",
    browse?: BrowseScope,
  ): Promise<DocRevertAnswer>;
  // RFC FO classification ops. Optional, like the statement rulings: without
  // documentClassify the viewer offers no Classify action, and without
  // documentAcceptClassification a pending classification is not shown.
  //
  // documentClassify says what the document is from the confirmed ontology.
  // `report` writes nothing; `propose` applies a unique rule match and files the
  // rest for review. A refusal rejects with the runtime's error text.
  documentClassify?(
    documentId: string,
    write: ClassifyWrite,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<ClassifyAnswer>;
  // documentAcceptClassification is the operator's acceptance of the pending
  // classification in the root's fields. Like the statement rulings, the runtime
  // takes it only from the off-run operator plane. Nothing pending rejects with
  // the runtime's nothing_pending error.
  documentAcceptClassification?(
    documentId: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<AcceptClassificationAnswer>;
  // documentEntityTypes lists the entity types in force for the tenant (from
  // describe_ontology), for re-typing a subject. Optional: without it the viewer
  // offers no change-type action.
  documentEntityTypes?(scope: DocScope, browse?: BrowseScope): Promise<string[]>;
  // RFC HU taxonomy navigator. Optional: without both, the explorer offers no
  // taxonomy view. ontologySchemes reads the tenant ontology's live concept
  // schemes (none while it is unconfirmed); ontologySchemeTree reads one level
  // of a scheme's concept tree and the documents placed directly on the node.
  // A refusal rejects with a RequestError carrying the server's code.
  ontologySchemes?(browse?: BrowseScope): Promise<TaxonomySchemes>;
  ontologySchemeTree?(req: SchemeTreeRequest, browse?: BrowseScope): Promise<SchemeTreePage>;
  // Annotation ops. Optional, like the rulings: without documentGetAnnotation
  // the viewer shows no annotations, and without documentSetAnnotation it offers
  // no Edit. Annotations exist only in the tenant scope; the viewer never calls
  // either for another scope.
  //
  // documentGetAnnotation returns every record of one chunk (a branch chunk, or a
  // document's root, which may carry both a document and a path record). No
  // record → an empty list.
  documentGetAnnotation?(
    chunkId: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ annotations: Annotation[] }>;
  // documentSetAnnotation writes an operator's edit as a manual record. A
  // refusal rejects with the runtime's error text.
  documentSetAnnotation?(
    edit: AnnotationEdit,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ annotation: Annotation }>;
  // documentAssetObjectUrl fetches an image chunk's bytes (RFC BO) WITH auth and
  // returns a blob object-URL for an <img src> — a bare <img src=/v1/...> can't
  // carry a bearer header. The CALLER must URL.revokeObjectURL when done. Absent
  // when the data source can't do a raw binary GET (a bare client with no
  // connection) → the viewer falls back to a placeholder.
  documentAssetObjectUrl?(
    chunkId: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<string>;
  // documentExportFile renders the document into a file (RFC GR —
  // GET /v1/_document/export/{id}): PDF, Word, HTML or Markdown (a Markdown
  // render with pictures arrives as a .zip). `filename` is the server's
  // Content-Disposition name, "" when it sent none. A refusal rejects with the
  // server's message. Absent, like documentAssetObjectUrl, when the data source
  // can't do a raw binary GET → the viewer offers only the .md / .canvas
  // downloads.
  documentExportFile?(
    documentId: string,
    scope: DocScope,
    format: RenderFormat,
    browse?: BrowseScope,
    opts?: DocumentExportOptions,
  ): Promise<{ blob: Blob; filename: string }>;
  documentUpdateChunk(
    id: string,
    revision: number,
    patch: ChunkPatch,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<ChunkDetail>;
  documentExportMd(
    documentId: string,
    scope: DocScope,
    includeMetadata: boolean,
    browse?: BrowseScope,
  ): Promise<{ markdown: string; title: string; document_id: string }>;
  // documentBacklinks returns the chunks that link TO this chunk (RFC BS) — the
  // "what links here" list, each enriched with the source's title/type/status +
  // whether the edge was auto-derived from a [[name]] wikilink.
  documentBacklinks(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ backlinks: Backlink[] }>;
  // documentRelated returns semantic neighbours of a chunk (RFC BS, vector
  // similarity). It REFUSES when no embedder is configured — the caller catches
  // the error and shows a "semantic search not configured" note. limit caps the
  // result count (server default when omitted).
  documentRelated(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
    limit?: number,
  ): Promise<{ related: RelatedChunk[] }>;
  // documentUnlinkedMentions returns chunks that mention this chunk's title but
  // don't link to it (RFC BS) — candidate links. `truncated` flags an elided tail.
  documentUnlinkedMentions(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
    limit?: number,
  ): Promise<{ unlinked_mentions: UnlinkedMention[]; truncated: boolean }>;
  // documentHistory returns a chunk's edit history (RFC BS) — revision numbers +
  // timestamps + actors, newest-relevant first as the server orders them.
  documentHistory(
    id: string,
    scope: DocScope,
    browse?: BrowseScope,
    limit?: number,
  ): Promise<{ chunk_id: string; revisions: ChunkRevision[] }>;
  // documentGetVersion returns one historical revision's body verbatim (RFC BS).
  documentGetVersion(
    id: string,
    revision: number,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ chunk_id: string; revision: number; body: string }>;
  // documentDiff returns a unified-diff text between two revisions of a chunk
  // (RFC BS) — from_revision → to_revision.
  documentDiff(
    id: string,
    fromRevision: number,
    toRevision: number,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{
    chunk_id: string;
    from_revision: number;
    to_revision: number;
    diff: string;
  }>;
  // documentExportCanvas returns the whole document as a node/edge canvas graph
  // (RFC BS), downloaded as a `.canvas` (JSON) file by the viewer.
  documentExportCanvas(
    documentId: string,
    scope: DocScope,
    browse?: BrowseScope,
  ): Promise<{ canvas: CanvasDoc; document_id: string }>;
}

// DOCUMENT_PATH_PAGES bounds the documentPath scan: that many pages of the
// largest size the runtime serves. Subject-homed facts are document dirents too,
// so a scope can hold tens of thousands; past the bound the lookup gives up and
// the document simply opens without a tree position.
const DOCUMENT_PATH_PAGES = 4;
const DOCUMENT_PATH_PAGE_LIMIT = 5000;

// nonEmpty keeps the filters that are set, so an unset one is not sent as "".
function nonEmpty(f: PathLsFilters | undefined): PathLsFilters {
  const out: PathLsFilters = {};
  if (f?.name_contains) out.name_contains = f.name_contains;
  if (f?.type) out.type = f.type;
  if (f?.status) out.status = f.status;
  return out;
}

// dataLayerFromClient maps a @loomcycle/client instance onto the
// ExplorerDataLayer. Path ops route to client.path (POST /v1/_path); document
// ops to client.document (POST /v1/_document) — both op-discriminated.
//
// browse is passed straight through as the client's opts second argument: a
// BrowseScope ({scopeId?, tenant?}) is structurally the client's browse opts, so
// the SDK serializes it to ?scope_id= / ?tenant= (empty/undefined → the caller's
// own subject, byte-identical to the pre-RFC-AS behaviour). Responses are
// op-varying `unknown`, cast to the kept shapes the components consume.
//
// jsonPost (the connection path) reaches the RFC FS review routes when the
// client has no method for them; see reviewOps.
export function dataLayerFromClient(
  client: LoomcycleClient,
  assetFetch?: AssetFetch,
  jsonPost?: JsonPost,
): ExplorerDataLayer {
  return {
    ...reviewOps(client, jsonPost),
    pathLs: (path, scope, recursive, browse, page) =>
      client.path(
        {
          op: "ls",
          path,
          scope,
          recursive,
          ...(page?.limit ? { limit: page.limit } : {}),
          ...(page?.cursor ? { cursor: page.cursor } : {}),
          ...(page?.withCounts ? { with_counts: true } : {}),
          ...nonEmpty(page?.filters),
        },
        browse,
      ) as Promise<PathLsResult>,
    // stat refuses a path with no dirent; that refusal IS the answer "implicit"
    // here (the path came from a listing, so it exists). Any other failure —
    // network, auth — is not an answer and propagates. Matched by name, not
    // instanceof: the host's client may be a different copy of the package.
    pathIsStored: (path, scope, browse) =>
      client.path({ op: "stat", path, scope }, browse).then(
        () => true,
        (e: unknown) => {
          if ((e as { name?: string } | null)?.name === "SubstrateToolRefusedError") return false;
          throw e;
        },
      ),
    // One recursive listing of document dirents, followed page by page until the
    // document turns up.
    documentPath: async (documentId, scope, browse) => {
      let cursor: string | undefined;
      for (let page = 0; page < DOCUMENT_PATH_PAGES; page++) {
        const resp = (await client.path(
          {
            op: "ls",
            path: "/",
            scope,
            recursive: true,
            kind_filter: "document",
            limit: DOCUMENT_PATH_PAGE_LIMIT,
            ...(cursor ? { cursor } : {}),
          },
          browse,
        )) as PathLsResult;
        const hit = (resp.entries ?? []).find(
          (e) => (e.resource_ref as { document_id?: string } | undefined)?.document_id === documentId,
        );
        if (hit) return hit.full_path;
        cursor = resp.next_cursor || undefined;
        if (!cursor) return undefined;
      }
      return undefined;
    },
    pathMkdir: (path, scope, browse) =>
      client.path({ op: "mkdir", path, scope }, browse),
    pathMv: (from, to, scope, browse) =>
      client.path({ op: "mv", path: from, to, scope }, browse),
    pathRm: (path, scope, recursive, browse) =>
      client.path({ op: "rm", path, scope, recursive }, browse),
    // The `as unknown as DocumentToolInput` casts below are the same pinned-SDK
    // workaround documentReorderChunk already uses, for a different reason: the
    // published @loomcycle/client still types `scope` as "agent" | "user", from
    // when Documents refused tenant scope. The runtime has accepted tenant since
    // v1.41.0 and adapters/ts is fixed at source, so these casts come out on the
    // next client publish — they are not papering over a wire mismatch, they are
    // waiting for a version bump.
    documentCreate: (title, path, scope, browse) =>
      client.document(
        { op: "create_document", title, path, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{
        document_id: string;
        root_chunk_id?: string;
        title?: string;
        path?: string;
      }>,
    documentDelete: (id, scope, browse) =>
      client.document({ op: "delete_document", id, scope } as unknown as DocumentToolInput, browse),
    // copy_documents / move_documents are newer than the pinned SDK type; the
    // /v1/_document passthrough takes them verbatim.
    documentsTransfer: (req, browse) =>
      client.document(transferInput(req) as unknown as DocumentToolInput, browse) as Promise<TransferResult>,
    documentGet: (id, scope, browse) =>
      client.document({ op: "get_document", id, scope } as unknown as DocumentToolInput, browse) as Promise<DocumentMeta>,
    documentsSummary: (opts, scope, browse) =>
      client.document(
        // documents_summary + document_ids are RFC BN wire additions the pinned
        // SDK type doesn't enumerate; the /v1/_document passthrough accepts them
        // verbatim, so cast past DocumentToolInput (same pattern as update_chunk).
        {
          op: "documents_summary",
          scope,
          ...(opts.documentIds ? { document_ids: opts.documentIds } : {}),
          ...(opts.underPath ? { under_path: opts.underPath } : {}),
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ documents: DocSummary[] }>,
    documentQueryChunks: (documentId, scope, browse) =>
      client.document(
        // with_summary (RFC HA) puts each chunk's own brief on its row, so the
        // outline's hover cards need no call; an older runtime ignores it.
        {
          op: "query_chunks",
          document_id: documentId,
          scope,
          limit: 1000,
          with_summary: true,
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ chunks: ChunkRow[] }>,
    documentGetChunk: (id, scope, browse) =>
      client.document({ op: "get_chunk", id, scope } as unknown as DocumentToolInput, browse) as Promise<ChunkDetail>,
    documentCreateChunk: (documentId, parentId, patch, scope, browse, afterId) =>
      client.document(
        {
          op: "create_chunk",
          document_id: documentId,
          parent_id: parentId,
          scope,
          ...(afterId ? { after_id: afterId } : {}),
          ...patch,
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<ChunkDetail>,
    documentReorderChunk: (id, direction, scope, browse) =>
      client.document(
        // reorder_chunk is an RFC BP wire op the pinned SDK type doesn't
        // enumerate; the /v1/_document passthrough accepts it verbatim.
        { op: "reorder_chunk", id, direction, scope } as unknown as DocumentToolInput,
        browse,
      ),
    documentDeleteChunk: (id, scope, browse) =>
      client.document({ op: "delete_chunk", id, scope } as unknown as DocumentToolInput, browse),
    documentSetAsset: (chunkId, mediaType, dataBase64, filename, scope, browse) =>
      client.document(
        // set_asset is an RFC BO wire op the pinned SDK type doesn't enumerate;
        // the /v1/_document passthrough accepts it verbatim.
        {
          op: "set_asset",
          id: chunkId,
          media_type: mediaType,
          data: dataBase64,
          ...(filename ? { filename } : {}),
          scope,
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<ChunkDetail>,
    documentGetEdges: (documentId, scope, browse, page) =>
      client.document(
        // get_edges is an RFC BN P4 wire op the pinned SDK type doesn't
        // enumerate; the /v1/_document passthrough accepts it verbatim.
        {
          op: "get_edges",
          document_id: documentId,
          scope,
          ...(page?.after ? { after: page.after } : {}),
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<DocEdgesPage>,
    // RFC FN statement ops — the same passthrough cast: new wire ops the pinned
    // SDK type doesn't enumerate.
    documentGetEdge: (id, scope, browse) =>
      client.document(
        { op: "get_edge", id, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ statement: DocEdge }>,
    documentAcceptStatement: (id, scope, browse, reason) =>
      client.document(
        {
          op: "accept_statement",
          id,
          scope,
          ...(reason ? { reason } : {}),
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ id: string; status: StatementStatus }>,
    documentRejectStatement: (id, reason, scope, browse) =>
      client.document(
        { op: "reject_statement", id, reason, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ id: string; status: StatementStatus }>,
    documentListStatements: (scope, browse, opts) =>
      client.document(
        {
          op: "list_statements",
          scope,
          ...(opts?.status ? { status: opts.status } : {}),
          ...(opts?.kind ? { kind: opts.kind } : {}),
          ...(opts?.limit ? { limit: opts.limit } : {}),
          ...(opts?.after ? { after: opts.after } : {}),
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ statements: DocEdge[]; truncated?: boolean; next_cursor?: string }>,
    // RFC FO classification ops — the same passthrough cast.
    documentClassify: (documentId, write, scope, browse) =>
      client.document(
        { op: "classify", document_id: documentId, write, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<ClassifyAnswer>,
    documentEntityTypes: (scope, browse) =>
      client
        .document({ op: "describe_ontology", scope } as unknown as DocumentToolInput, browse)
        .then(entityTypeNames),
    documentAcceptClassification: (documentId, scope, browse) =>
      client.document(
        { op: "accept_classification", document_id: documentId, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<AcceptClassificationAnswer>,
    // Annotation ops — the same passthrough cast: wire ops newer than the
    // pinned SDK type.
    documentGetAnnotation: (chunkId, scope, browse) =>
      client.document(
        { op: "get_annotation", id: chunkId, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ annotations: Annotation[] }>,
    documentSetAnnotation: (edit, scope, browse) =>
      client.document(setAnnotationInput(edit, scope) as unknown as DocumentToolInput, browse) as Promise<{
        annotation: Annotation;
      }>,
    documentUpdateChunk: (id, revision, patch, scope, browse) =>
      client.document(
        // `patch.fields` is unknown but DocumentToolInput.fields is a typed
        // Record; the cast reconciles the spread (the server accepts arbitrary
        // JSON there). Op order + arg names mirror the wire contract exactly.
        {
          op: "update_chunk",
          id,
          revision,
          scope,
          ...patch,
        } as DocumentToolInput,
        browse,
      ) as Promise<ChunkDetail>,
    documentExportMd: (documentId, scope, includeMetadata, browse) =>
      client.document(
        {
          op: "export_md",
          document_id: documentId,
          scope,
          include_metadata: includeMetadata,
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ markdown: string; title: string; document_id: string }>,
    // RFC BS document-connections + history + canvas ops. Same `as unknown as
    // DocumentToolInput` passthrough as documentGetEdges — new wire ops the pinned
    // SDK type doesn't enumerate; the /v1/_document passthrough accepts them
    // verbatim (adapters/ts is fixed at source, so the casts come out on the next
    // client publish).
    documentBacklinks: (id, scope, browse) =>
      client.document(
        { op: "backlinks", id, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ backlinks: Backlink[] }>,
    documentRelated: (id, scope, browse, limit) =>
      client.document(
        {
          op: "related",
          id,
          scope,
          ...(limit ? { limit } : {}),
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ related: RelatedChunk[] }>,
    documentUnlinkedMentions: (id, scope, browse, limit) =>
      client.document(
        {
          op: "unlinked_mentions",
          id,
          scope,
          ...(limit ? { limit } : {}),
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ unlinked_mentions: UnlinkedMention[]; truncated: boolean }>,
    documentHistory: (id, scope, browse, limit) =>
      client.document(
        {
          op: "history",
          id,
          scope,
          ...(limit ? { limit } : {}),
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ chunk_id: string; revisions: ChunkRevision[] }>,
    documentGetVersion: (id, revision, scope, browse) =>
      client.document(
        { op: "get_version", id, revision, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ chunk_id: string; revision: number; body: string }>,
    documentDiff: (id, fromRevision, toRevision, scope, browse) =>
      client.document(
        {
          op: "diff",
          id,
          from_revision: fromRevision,
          to_revision: toRevision,
          scope,
        } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{
        chunk_id: string;
        from_revision: number;
        to_revision: number;
        diff: string;
      }>,
    documentExportCanvas: (documentId, scope, browse) =>
      client.document(
        { op: "export_canvas", document_id: documentId, scope } as unknown as DocumentToolInput,
        browse,
      ) as Promise<{ canvas: CanvasDoc; document_id: string }>,
    // Present only when an AssetFetch was supplied (the connection path); a bare
    // client can't do the raw binary GET, so the op is omitted and the viewer
    // shows a placeholder.
    // The taxonomy routes are plain GETs the pinned client has no method for:
    // read over the connection's raw GET, like the image assets.
    ...(assetFetch ? taxonomyOps(assetFetch) : {}),
    ...(assetFetch
      ? {
          documentAssetObjectUrl: async (chunkId, scope, browse) => {
            const q = new URLSearchParams({ scope });
            if (browse?.scopeId) q.set("scope_id", browse.scopeId);
            if (browse?.tenant) q.set("tenant", browse.tenant);
            const resp = await assetFetch(
              `/v1/_document/asset/${encodeURIComponent(chunkId)}?${q.toString()}`,
            );
            if (!resp.ok) throw new Error(`asset fetch failed: ${resp.status}`);
            const blob = await resp.blob();
            return URL.createObjectURL(blob);
          },
          documentExportFile: async (documentId, scope, format, browse, opts) => {
            const resp = await assetFetch(documentExportPath(documentId, scope, format, browse, opts));
            if (!resp.ok) {
              throw new Error(errorMessageFromBody(await resp.text(), resp.status, resp.statusText));
            }
            const blob = await resp.blob();
            return {
              blob,
              filename: filenameFromContentDisposition(resp.headers.get("Content-Disposition")) ?? "",
            };
          },
        }
      : {}),
  };
}

function taxonomyOps(get: AssetFetch): Pick<ExplorerDataLayer, "ontologySchemes" | "ontologySchemeTree"> {
  const getJSON = jsonGetFrom(get);
  return {
    ontologySchemes: (browse) => getJSON(ontologyPath(browse)).then(schemesFromOntology),
    ontologySchemeTree: (req, browse) => getJSON(schemeTreePath(req, browse)) as Promise<SchemeTreePage>,
  };
}

// documentExportPath builds the export route's path + query. Unset options are
// left out, so the server's defaults apply.
export function documentExportPath(
  documentId: string,
  scope: DocScope,
  format: RenderFormat,
  browse?: BrowseScope,
  opts?: DocumentExportOptions,
): string {
  const q = new URLSearchParams({ format, scope });
  if (browse?.scopeId) q.set("scope_id", browse.scopeId);
  if (browse?.tenant) q.set("tenant", browse.tenant);
  if (opts?.chunk) q.set("chunk", opts.chunk);
  if (opts?.toc) q.set("toc", "true");
  if (opts?.titlePage) q.set("title_page", "true");
  if (opts?.pageSize) q.set("page_size", opts.pageSize);
  if (opts?.language) q.set("language", opts.language);
  if (opts?.provenance === false) q.set("provenance", "false");
  return `/v1/_document/export/${encodeURIComponent(documentId)}?${q.toString()}`;
}

// ReviewClient is the part of a newer @loomcycle/client this package reads when
// present: the review methods arrived after the client version it pins.
interface ReviewClient {
  ruleStatements?: (
    action: "accept" | "reject",
    select: { ids: string[] } | { filter: DocRulingFilter },
    opts: {
      reason?: string;
      dryRun?: boolean;
      expectCount?: number;
      max?: number;
      scope?: "tenant" | "user";
      scopeId?: string;
      tenant?: string;
    },
  ) => Promise<DocRulingAnswer>;
  revertRuling?: (
    rulingId: string,
    opts: { scope?: "tenant" | "user"; scopeId?: string; tenant?: string },
  ) => Promise<DocRevertAnswer>;
}

// reviewOps is the bulk ruling and its undo: through the client's own methods
// when it has them, else a JSON POST over the connection, else absent — and
// absent means the viewer offers no bulk action.
function reviewOps(
  client: LoomcycleClient,
  jsonPost?: JsonPost,
): Pick<ExplorerDataLayer, "documentRuleStatements" | "documentRevertRuling"> {
  const c = client as unknown as ReviewClient;
  const tenantQuery = (browse?: BrowseScope) => (browse?.tenant ? `?tenant=${encodeURIComponent(browse.tenant)}` : "");
  const out: Pick<ExplorerDataLayer, "documentRuleStatements" | "documentRevertRuling"> = {};
  if (typeof c.ruleStatements === "function") {
    out.documentRuleStatements = (req, browse) =>
      c.ruleStatements!(req.action, req.ids ? { ids: req.ids } : { filter: req.filter! }, {
        reason: req.reason,
        dryRun: req.dry_run,
        expectCount: req.expect_count,
        max: req.max,
        scope: req.scope,
        scopeId: req.scope_id,
        tenant: browse?.tenant,
      });
  } else if (jsonPost) {
    out.documentRuleStatements = (req, browse) =>
      jsonPost(`/v1/_statements/rule${tenantQuery(browse)}`, req) as Promise<DocRulingAnswer>;
  }
  // The subject whose user documents a revert acts on, as its ruling did.
  const scopeIdOf = (scope: "tenant" | "user", browse?: BrowseScope) =>
    scope === "user" && browse?.scopeId ? browse.scopeId : undefined;
  if (typeof c.revertRuling === "function") {
    out.documentRevertRuling = (rulingId, scope, browse) =>
      c.revertRuling!(rulingId, { scope, scopeId: scopeIdOf(scope, browse), tenant: browse?.tenant });
  } else if (jsonPost) {
    out.documentRevertRuling = (rulingId, scope, browse) => {
      const scopeId = scopeIdOf(scope, browse);
      return jsonPost(`/v1/_statements/revert${tenantQuery(browse)}`, {
        ruling_id: rulingId,
        scope,
        ...(scopeId ? { scope_id: scopeId } : {}),
      }) as Promise<DocRevertAnswer>;
    };
  }
  return out;
}

// The data layer reaches the components through context — no module-global
// singleton. The root (<PathExplorer> / <DocumentViewer>) builds it once
// (useMemo over connection identity) and provides it; nested panels/modals read
// it via useExplorerData().
const ExplorerDataContext = createContext<ExplorerDataLayer | null>(null);

export function ExplorerDataProvider({
  value,
  children,
}: {
  value: ExplorerDataLayer;
  children: ReactNode;
}) {
  return (
    <ExplorerDataContext.Provider value={value}>
      {children}
    </ExplorerDataContext.Provider>
  );
}

export function useExplorerData(): ExplorerDataLayer {
  const v = useContext(ExplorerDataContext);
  if (!v) {
    throw new Error(
      "useExplorerData must be used within <PathExplorer> or <DocumentViewer> (no ExplorerDataLayer in context)",
    );
  }
  return v;
}
