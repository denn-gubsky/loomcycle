import type { CSSProperties, ReactNode } from "react";
import { buildState, makeT, useFormat } from "@loomcycle/i18n";
import { NAMESPACE, en, type EnKey } from "../i18n/en";
import { useExT } from "../i18n/text";
import type { DirListing, DirMap } from "../lib/lazyPathTree";
import type { PathEntry } from "../types";
import type { CardSpec } from "./AnnotationCard";
import { ANNOTATION_ENTRY } from "../lib/annotation";
import {
  docColor,
  effectiveScheme,
  rowTint,
  statusDotColor,
  type DocSummary,
} from "../lib/colorScheme";
import { TreeIcon, TreeItem, TreeMarks, treeKeyDown, type TreeIconKind } from "./TreeRow";

// PathTree renders the RFC AL dirent tree from per-directory listings (see
// lib/lazyPathTree): a directory's children exist only once it has been opened
// and listed. The expand set, the loading and the paging are owned by the
// caller; this component only draws them — a caret per directory, a status row
// while a directory loads / is empty / failed, and a "load more" row while a
// directory has pages left.

export interface PathNode {
  name: string;
  fullPath: string;
  kind: string; // directory | document | volume_mount | memory_entry
  resourceRef?: unknown;
  // hasChildren: a non-directory (a document) that also has names beneath it,
  // so it opens like a directory while its name still opens the document.
  hasChildren?: boolean;
  // listing is this node's children's load state; undefined = never listed
  // (and always undefined for a node that cannot be opened).
  listing?: DirListing;
  // documents: how many documents the reader may open under this folder, when
  // the runtime's listing says (RFC HA). Never worked out here from the
  // folders that happen to be open — that number would be wrong.
  documents?: number;
  // documentsCapped: the count stopped at its cap (more than `documents`).
  documentsCapped?: boolean;
  // matched: in a filtered listing, the entry's own document matched (RFC HA).
  matched?: boolean;
  children: PathNode[];
}

// buildLazyTree turns the listings into a hierarchy rooted at `dir` ("" =
// root). A one-level listing already includes implicit directories (the runtime
// synthesizes them from deeper descendants), so nothing is synthesized here.
export function buildLazyTree(dirs: DirMap, dir = ""): PathNode[] {
  const listing = dirs.get(dir);
  if (!listing) return [];
  const nodes = listing.entries.map((e): PathNode => {
    // The prefix check keeps a malformed entry (a child spelled like its own
    // directory) from recursing forever.
    const hasChildren = e.kind !== "directory" && e.has_children === true;
    const opens = (e.kind === "directory" || hasChildren) && e.full_path.startsWith(`${dir}/`);
    const documents = folderDocuments(e);
    return {
      name: e.name,
      fullPath: e.full_path,
      kind: e.kind,
      resourceRef: e.resource_ref,
      ...(hasChildren ? { hasChildren } : {}),
      ...(documents !== undefined ? { documents } : {}),
      ...(documents !== undefined && e.documents_capped === true ? { documentsCapped: true } : {}),
      ...(e.matched === true ? { matched: true } : {}),
      listing: opens ? dirs.get(e.full_path) : undefined,
      children: opens ? buildLazyTree(dirs, e.full_path) : [],
    };
  });
  nodes.sort((a, b) => {
    const ad = a.kind === "directory";
    const bd = b.kind === "directory";
    if (ad !== bd) return ad ? -1 : 1; // directories first
    return a.name.localeCompare(b.name);
  });
  return nodes;
}

// folderDocuments reads a folder entry's document count when the runtime
// sends one (RFC HA's `documents` on a listing entry) — on a directory, or on a
// document with names below it, where it counts those names. The capability is
// detected from the field itself, so an older runtime simply leaves the slot
// empty.
export function folderDocuments(e: PathEntry): number | undefined {
  if (e.kind !== "directory" && e.has_children !== true) return undefined;
  const n = (e as { documents?: unknown }).documents;
  return typeof n === "number" && Number.isFinite(n) && n >= 0 ? Math.floor(n) : undefined;
}

// formatCount is the count slot's text: exact below 10,000 (the runtime's cap),
// and a capped count as "10k+" — the runtime stopped counting there, so the
// number is a floor, not a total. `num` writes an exact number (the reader's
// locale in the tree; en-US by default).
export function formatCount(n: number, capped?: boolean, num: (n: number) => string = enNumber): string {
  if (capped) return `${n >= 1000 ? `${Math.floor(n / 1000)}k` : n}+`;
  return n >= 10000 ? `${Math.floor(n / 1000)}k` : num(n);
}

const enNumber = (n: number) => n.toLocaleString("en-US");

type Vars = Readonly<Record<string, string | number>>;
type Translate = (key: EnKey, vars?: Vars) => string;
const englishT: Translate = makeT(buildState({}), NAMESPACE, en);

// countMessage is the count's accessible name: the number in full, and what it
// counts (under a filter, the documents that match). countLabel is its text.
export function countMessage(
  n: number,
  capped: boolean | undefined,
  filtered: boolean | undefined,
): { key: EnKey; vars: Vars } {
  const key: EnKey = filtered
    ? capped
      ? "tree.count.matchingCapped"
      : "tree.count.matching"
    : capped
      ? "tree.count.documentsCapped"
      : "tree.count.documents";
  return { key, vars: { count: n } };
}

export function countLabel(
  n: number,
  capped: boolean | undefined,
  filtered: boolean | undefined,
  t: Translate = englishT,
): string {
  const m = countMessage(n, capped, filtered);
  return t(m.key, m.vars);
}

// The icon of each entry kind; an unknown kind draws as a document.
const KIND_ICON: Record<string, TreeIconKind> = {
  directory: "folder",
  document: "document",
  volume_mount: "volume",
  memory_entry: "memory",
};

// isAnnotationEntry: the reserved `_annotation` document of a folder.
export function isAnnotationEntry(node: Pick<PathNode, "kind" | "name">): boolean {
  return node.kind === "document" && node.name === ANNOTATION_ENTRY;
}

// nodeBrief is a row's brief (shown in its card): a document's own, and for
// a folder the brief of its `_annotation` document — known only once the
// folder has been listed, which is when its children's summaries arrive. No
// extra call is made for it.
export function nodeBrief(node: PathNode, summaries?: Map<string, DocSummary>): string | undefined {
  if (node.kind === "directory") {
    const ann = node.children.find(isAnnotationEntry);
    return ann ? documentSummaryOf(ann, summaries)?.brief || undefined : undefined;
  }
  if (isAnnotationEntry(node)) return undefined; // its brief is the folder's
  return documentSummaryOf(node, summaries)?.brief || undefined;
}

export interface PathTreeProps {
  tree: PathNode[];
  // root is the root directory's listing (its status/paging rows).
  root?: DirListing;
  expanded: ReadonlySet<string>;
  onToggle: (dir: string) => void;
  // onLoadMore fetches a directory's next page ("" = root); onRetry re-tries a
  // directory whose listing failed.
  onLoadMore: (dir: string) => void;
  onRetry: (dir: string) => void;
  selectedPath?: string;
  onSelect: (node: PathNode) => void;
  // RFC BN: per-document display metadata keyed by document_id, used to color a
  // document row + badge its type/status. Unset → neutral rows (prior behavior).
  summaries?: Map<string, DocSummary>;
  // Search (RFC GZ): the rows whose names match, and the one the search is on.
  searchHits?: ReadonlySet<string>;
  searchCurrent?: string;
  // filtered: the tree is a filtered listing from the runtime (RFC HA). A
  // document that matched itself is marked; one kept only for what is below
  // it is drawn quieter; counts are of matches.
  filtered?: boolean;
}

// nodeCard is a row's annotation card: what the tree already knows — the
// document summaries it loads, and a folder's brief from its `_annotation`.
// `folderType` is the word a folder's card shows for its type.
export function nodeCard(node: PathNode, summaries?: Map<string, DocSummary>, folderType = "folder"): CardSpec {
  const summary = documentSummaryOf(node, summaries);
  return {
    title: summary?.title || node.name,
    type: node.kind === "directory" ? folderType : summary?.type,
    status: summary?.status,
    path: node.fullPath,
    brief: nodeBrief(node, summaries),
  };
}

export default function PathTree(props: PathTreeProps) {
  const t = useExT();
  const { tree, root } = props;
  if (!root || (!root.loaded && root.loading)) {
    return (
      <div className="empty">
        <p>{t("tree.loading")}</p>
      </div>
    );
  }
  if (root.loaded && tree.length === 0 && !root.nextCursor) {
    return (
      <div className="empty">
        <p>
          {props.filtered ? t("tree.emptyFiltered") : t("tree.empty")}
        </p>
      </div>
    );
  }
  const top = visibleChildren(tree);
  // One tab stop: the selected row while it is drawn, else the first row.
  const tabStop =
    props.selectedPath && isDrawn(top, props.expanded, props.selectedPath) ? props.selectedPath : top[0]?.fullPath;
  return (
    <ul className="etree path-tree" role="tree" aria-label={t("tree.pathTree")} onKeyDown={treeKeyDown}>
      {top.map((n) => (
        <PathTreeNode key={n.fullPath} node={n} depth={0} tabStop={tabStop} {...props} />
      ))}
      <ListingRows dir="" listing={root} {...props} />
    </ul>
  );
}

// ListingRows draws the trailing rows of a directory's children: its status
// (loading / empty / failed) and, while pages remain, a "load more" button.
// Entries are never dropped silently — a clipped directory always ends in one.
function ListingRows({
  dir,
  listing,
  depth,
  onLoadMore,
  onRetry,
  filtered,
}: { dir: string; listing?: DirListing; depth?: number } & PathTreeProps) {
  const t = useExT();
  const rows: ReactNode[] = [];
  // Indented as the directory's children are (the root's rows at depth 0).
  const indent = { "--etree-depth": depth === undefined ? 0 : depth + 1 } as CSSProperties;
  // A folder holding only its `_annotation` draws no child row, so it reads empty.
  const shown = listing ? listing.entries.filter((e) => !isAnnotationEntry(e)).length : 0;
  if (!listing || (listing.loading && listing.entries.length === 0)) {
    rows.push(
      <li key="status" className="path-status" role="none" style={indent}>
        <span className="path-implicit">{t("tree.dirLoading")}</span>
      </li>,
    );
  } else if (listing.error) {
    rows.push(
      <li key="status" className="path-status" role="none" style={indent}>
        {/* The root's failure is already the banner above the tree. */}
        {dir !== "" && <span className="path-err">{t("tree.loadFailed", { error: listing.error })}</span>}{" "}
        <button type="button" className="path-more" onClick={() => onRetry(dir)}>
          {t("tree.retry")}
        </button>
      </li>,
    );
  } else if (listing.loaded && shown === 0 && !listing.nextCursor && dir !== "") {
    rows.push(
      <li key="status" className="path-status" role="none" style={indent}>
        <span className="path-implicit">{filtered ? t("tree.noMatch") : t("tree.dirEmpty")}</span>
      </li>,
    );
  }
  if (listing?.nextCursor && !listing.error) {
    rows.push(
      <li key="more" className="path-status" role="none" style={indent}>
        <button
          type="button"
          className="path-more"
          disabled={listing.loading}
          onClick={() => onLoadMore(dir)}
        >
          {/* A filtered page can stop early, even empty, with more after it:
              its cursor means "maybe more", not "this many more". */}
          {listing.loading
            ? filtered
              ? t("tree.looking")
              : t("tree.dirLoading")
            : filtered
              ? t("tree.lookMore")
              : t("tree.loadMore", { count: listing.entries.length })}
        </button>
      </li>,
    );
  }
  return <>{rows}</>;
}

// documentSummaryOf returns the summary for a `document` node (by its dirent's
// document_id), or undefined for a non-document node / missing summary.
export function documentSummaryOf(node: PathNode, summaries?: Map<string, DocSummary>): DocSummary | undefined {
  if (node.kind !== "document" || !summaries) return undefined;
  const ref = node.resourceRef as { document_id?: string } | undefined;
  return ref?.document_id ? summaries.get(ref.document_id) : undefined;
}

// visibleChildren drops a folder's `_annotation` entry from the rows drawn: its
// brief is the folder's (nodeBrief reads it from the built tree, so the entry
// stays in the tree and only its row is left out).
function visibleChildren(nodes: PathNode[]): PathNode[] {
  return nodes.filter((n) => !isAnnotationEntry(n));
}

// isDrawn: whether the row for `path` is rendered — it exists, is not a hidden
// `_annotation` entry, and every directory above it is open.
function isDrawn(nodes: PathNode[], expanded: ReadonlySet<string>, path: string): boolean {
  for (const n of visibleChildren(nodes)) {
    if (n.fullPath === path) return true;
    const open = (n.kind === "directory" || n.hasChildren === true) && expanded.has(n.fullPath);
    if (open && path.startsWith(`${n.fullPath}/`) && isDrawn(n.children, expanded, path)) return true;
  }
  return false;
}

function PathTreeNode(props: { node: PathNode; depth: number; tabStop?: string } & PathTreeProps) {
  const {
    node,
    depth,
    tabStop,
    expanded,
    onToggle,
    selectedPath,
    onSelect,
    summaries,
    searchHits,
    searchCurrent,
    filtered,
  } = props;
  const t = useExT();
  const format = useFormat();
  // A directory opens, and so does a document with names beneath it (RFC GC):
  // its caret lists them while the row still opens the document. Children are
  // unknown until listed, so the caret is live even before then.
  const isDir = node.kind === "directory" || node.hasChildren === true;
  const isOpen = isDir && expanded.has(node.fullPath);
  const isSelected = selectedPath === node.fullPath;
  const summary = documentSummaryOf(node, summaries);
  const scheme = summary ? effectiveScheme(summary.color_scheme) : undefined;
  const coloured = !!summary?.color_enabled;
  const hit = searchHits?.has(node.fullPath);
  // Under a filter a document either matched itself or is there only for the
  // names below it; folders never match themselves, so they carry no mark.
  const filterMark =
    filtered && node.kind !== "directory" ? (node.matched ? "filter-match" : "filter-kept") : undefined;
  return (
    <TreeItem
      className={`path-node kind-${node.kind}`}
      rowClassName={
        searchCurrent === node.fullPath ? "search-hit search-current" : hit ? "search-hit" : filterMark
      }
      card={nodeCard(node, summaries, t("tree.folderType"))}
      count={
        // The slot is on every folder row and stays empty until the runtime
        // sends a count (RFC HA); a document with names below it shows one
        // when it is sent.
        node.kind === "directory" || node.documents !== undefined ? (
          <span
            className={`etree-count${node.documentsCapped ? " capped" : ""}`}
            aria-label={
              node.documents !== undefined ? countLabel(node.documents, node.documentsCapped, filtered, t) : undefined
            }
          >
            {node.documents !== undefined ? formatCount(node.documents, node.documentsCapped, format.number) : undefined}
          </span>
        ) : undefined
      }
      depth={depth}
      expandable={isDir}
      expanded={isOpen}
      onToggle={() => onToggle(node.fullPath)}
      selected={isSelected}
      onSelect={() => onSelect(node)}
      tabbable={node.fullPath === tabStop}
      icon={<TreeIcon kind={isAnnotationEntry(node) ? "annotation" : (KIND_ICON[node.kind] ?? "document")} />}
      name={node.name}
      marks={
        <TreeMarks
          bare
          type={summary?.type}
          status={summary?.status}
          statusColor={statusDotColor(summary?.status, coloured ? scheme : undefined)}
        />
      }
      style={coloured && scheme ? rowTint(docColor(summary?.type, summary?.status, scheme)) : undefined}
    >
      {isOpen ? (
        <>
          {visibleChildren(node.children).map((c) => (
            <PathTreeNode key={c.fullPath} {...props} node={c} depth={depth + 1} />
          ))}
          <ListingRows {...props} dir={node.fullPath} listing={node.listing} />
        </>
      ) : undefined}
    </TreeItem>
  );
}
