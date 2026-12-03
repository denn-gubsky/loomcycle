import type { CSSProperties, ReactNode } from "react";
import { useFormat } from "@loomcycle/i18n";
import { useMvT } from "../i18n/text";
import type { MemoryEmbeddingMeta, MemoryEntry, MemoryScopeIDSummary } from "../types";
import { countLabel, formatCount, keyLevel, leafName, requestPrefix, type KeyLevel } from "../lib/keyTree";
import { isComplete, type PagedListing } from "../lib/pagedListing";
import { setTime } from "../lib/entryTime";
import { MvIcon, TreeCount, TreeItem, treeKeyDown } from "./Pane";

// EntriesTree draws the Entries pane's one tree: the scope's subjects at the
// top level, each opening onto its keys grouped by prefix (lib/keyTree). It
// only draws — the listings, what is open and what is selected live in
// MemoryConsole, which fetches a folder's listing when the tree asks for one.

// A folder's (or a subject's) keys as read so far (lib/pagedListing), keyed by
// the folder; it is requested under the filter's prefix when that is narrower.
export interface Listing extends PagedListing {
  error?: string;
  // A "load more" is in flight.
  loading?: boolean;
}

export interface Subject {
  // The store scope_id; the tenant scope's placeholder for its one keyspace.
  id: string;
  label: string;
  summary?: MemoryScopeIDSummary;
}

export type Selection =
  | { kind: "subject"; subject: string }
  | { kind: "folder"; subject: string; prefix: string }
  | { kind: "entry"; subject: string; key: string; entry: MemoryEntry };

export const listingId = (subject: string, folderPrefix: string) => `${subject}\u0000${folderPrefix}`;
export const subjectNode = (subject: string) => `s\u0000${subject}`;
export const folderNode = (subject: string, prefix: string) => `f\u0000${subject}\u0000${prefix}`;

// A level is drawn from its own listing when it has one, else from a COMPLETE
// listing of an ancestor (which holds every key under it). Otherwise it needs a
// fetch of `need`. `partial` names the folders whose counts are floors.
export type Resolved =
  | {
      kind: "ready";
      level: KeyLevel;
      partial: readonly string[];
      meta: Record<string, MemoryEmbeddingMeta>;
      own?: { id: string; listing: Listing };
      error?: string;
    }
  | { kind: "missing"; need: string }
  | { kind: "outside" };

export function resolveLevel(
  listings: ReadonlyMap<string, Listing>,
  subject: string,
  folderPrefix: string,
  filter: string,
): Resolved {
  const req = requestPrefix(folderPrefix, filter);
  if (req === null) return { kind: "outside" };
  const id = listingId(subject, folderPrefix);
  const own = listings.get(id);
  if (own) {
    return {
      kind: "ready",
      level: keyLevel(own.entries, folderPrefix),
      partial: own.partial,
      meta: own.meta,
      own: { id, listing: own },
      error: own.error,
    };
  }
  const head = `${subject}\u0000`;
  for (const [aid, l] of listings) {
    if (!aid.startsWith(head) || l.error || !isComplete(l)) continue;
    if (!folderPrefix.startsWith(aid.slice(head.length))) continue;
    return {
      kind: "ready",
      level: keyLevel(
        l.entries.filter((e) => e.key.startsWith(req)),
        folderPrefix,
      ),
      partial: [],
      meta: l.meta,
    };
  }
  return { kind: "missing", need: id };
}

// planListings walks what is open and reports the listings the tree needs
// fetched (`missing`) and the ones it is drawn from (`used`, to refresh).
export function planListings(
  listings: ReadonlyMap<string, Listing>,
  subjects: readonly Subject[],
  expanded: ReadonlySet<string>,
  filter: string,
): { missing: string[]; used: string[] } {
  const missing = new Set<string>();
  const used = new Set<string>();
  const walk = (subject: string, prefix: string) => {
    const r = resolveLevel(listings, subject, prefix, filter);
    if (r.kind === "missing") {
      missing.add(r.need);
      return;
    }
    if (r.kind !== "ready") return;
    if (r.own) used.add(r.own.id);
    for (const f of r.level.folders) {
      if (expanded.has(folderNode(subject, f.prefix))) walk(subject, f.prefix);
    }
  };
  for (const s of subjects) if (expanded.has(subjectNode(s.id))) walk(s.id, "");
  return { missing: [...missing].sort(), used: [...used].sort() };
}

export interface EntriesTreeProps {
  subjects: Subject[];
  listings: ReadonlyMap<string, Listing>;
  expanded: ReadonlySet<string>;
  filter: string;
  selection: Selection | null;
  onToggle: (node: string) => void;
  onSelect: (sel: Selection) => void;
  // Read on in a listing that stopped with keys left (its "load more" row).
  onLoadMore: (listingId: string) => void;
  emptyText: string;
}

export default function EntriesTree(props: EntriesTreeProps) {
  const { subjects, listings, expanded, filter, selection, onToggle, onSelect, onLoadMore, emptyText } = props;
  const t = useMvT();
  const fmt = useFormat();
  const num = (n: number) => fmt.number(n);
  if (subjects.length === 0) return <div className="mv-tree-empty">{emptyText}</div>;

  const renderLevel = (subject: string, prefix: string, depth: number): ReactNode => {
    const r = resolveLevel(listings, subject, prefix, filter);
    if (r.kind === "outside") return [];
    if (r.kind === "missing") {
      return (
        <li role="none" className="mv-tree-note" style={noteStyle(depth)}>
          {t("common.loading")}
        </li>
      );
    }
    const rows: ReactNode[] = [];
    if (r.error) {
      rows.push(
        <li key="err" role="none" className="mv-tree-note mv-tree-err" style={noteStyle(depth)}>
          {r.error}
        </li>,
      );
    }
    for (const f of r.level.folders) {
      const node = folderNode(subject, f.prefix);
      const open = expanded.has(node);
      const { n, exact } = folderCount(listings, subject, f, r.partial);
      const selected = selection?.kind === "folder" && selection.subject === subject && selection.prefix === f.prefix;
      rows.push(
        <TreeItem
          key={`f:${f.prefix}`}
          depth={depth}
          expandable
          expanded={open}
          onToggle={() => onToggle(node)}
          selected={selected}
          onSelect={() => {
            onSelect({ kind: "folder", subject, prefix: f.prefix });
            if (!open) onToggle(node);
          }}
          tabbable={selected}
          icon={<MvIcon kind="folder" />}
          name={f.name || t("common.emptySegment")}
          title={f.prefix}
          count={<TreeCount text={formatCount(n, exact, num)} label={countLabel(n, exact, "keys", t)} />}
        >
          {open ? renderLevel(subject, f.prefix, depth + 1) : undefined}
        </TreeItem>,
      );
    }
    for (const e of r.level.leaves) {
      const selected = selection?.kind === "entry" && selection.subject === subject && selection.key === e.key;
      const emb = r.meta[e.key];
      const expires = setTime(e.expires_at);
      rows.push(
        <TreeItem
          key={`k:${e.key}`}
          depth={depth}
          expandable={false}
          expanded={false}
          onToggle={() => {}}
          selected={selected}
          onSelect={() => onSelect({ kind: "entry", subject, key: e.key, entry: e })}
          tabbable={selected}
          icon={<MvIcon kind="key" />}
          name={leafName(e.key, prefix)}
          title={e.key}
          marks={
            (emb || expires) && (
              <span className="etree-marks">
                {emb && (
                  <span
                    className="mv-mark mv-mark-embed"
                    title={t("tree.embTitle", { model: `${emb.provider}/${emb.model}`, dim: String(emb.dimension) })}
                  >
                    {t("tree.emb")}
                  </span>
                )}
                {expires && (
                  <span className="mv-mark mv-mark-ttl" title={t("tree.ttlTitle", { time: expires })}>
                    {t("tree.ttl")}
                  </span>
                )}
              </span>
            )
          }
        />,
      );
    }
    const tail = r.own?.listing;
    if (tail?.more) {
      rows.push(
        tail.loading ? (
          <li key="more" role="none" className="mv-tree-note" style={noteStyle(depth)}>
            {t("common.loading")}
          </li>
        ) : tail.stalled || tail.next === undefined ? (
          // The server cannot read on past this page (it predates the cursor).
          <li key="more" role="none" className="mv-tree-note" style={noteStyle(depth)}>
            {t("tree.moreNotShown")}
          </li>
        ) : (
          <li key="more" role="none" className="mv-tree-note mv-tree-more" style={noteStyle(depth)}>
            <button type="button" className="mv-more-btn" onClick={() => onLoadMore(r.own!.id)}>
              {t("tree.loadMore")}
            </button>
          </li>
        ),
      );
    }
    if (rows.length === 0) {
      rows.push(
        <li key="none" role="none" className="mv-tree-note" style={noteStyle(depth)}>
          {filter ? t("tree.noMatch") : t("tree.noKeys")}
        </li>,
      );
    }
    return rows;
  };

  return (
    <ul className="etree" role="tree" aria-label={t("tree.label")} onKeyDown={treeKeyDown}>
      {subjects.map((s, i) => {
        const node = subjectNode(s.id);
        const open = expanded.has(node);
        const selected = selection?.kind === "subject" && selection.subject === s.id;
        const count = subjectCount(s, listings, filter);
        return (
          <TreeItem
            key={s.id}
            depth={0}
            expandable
            expanded={open}
            onToggle={() => onToggle(node)}
            selected={selected}
            onSelect={() => {
              onSelect({ kind: "subject", subject: s.id });
              if (!open) onToggle(node);
            }}
            tabbable={selected || (selection === null && i === 0)}
            icon={<MvIcon kind="subject" />}
            name={s.label}
            title={s.label}
            count={count && <TreeCount text={formatCount(count.n, count.exact, num)} label={countLabel(count.n, count.exact, "keys", t)} />}
          >
            {open ? renderLevel(s.id, "", 1) : undefined}
          </TreeItem>
        );
      })}
    </ul>
  );
}

// subjectCount is the server's key count when it sent one; the tenant keyspace
// has no summary row, so its count comes from its unfiltered listing.
function subjectCount(
  s: Subject,
  listings: ReadonlyMap<string, Listing>,
  filter: string,
): { n: number; exact: boolean } | null {
  if (s.summary) return { n: s.summary.key_count, exact: true };
  if (filter) return null;
  const l = listings.get(listingId(s.id, ""));
  if (!l || l.error) return null;
  return { n: l.entries.length, exact: isComplete(l) };
}

// folderCount is a folder's key count. Once its own listing is in, it is that
// listing's — exact only when the listing holds every key; before that, it
// is what the parent's pages showed, a floor when a page boundary cut it.
export function folderCount(
  listings: ReadonlyMap<string, Listing>,
  subject: string,
  f: { prefix: string; count: number },
  parentPartial: readonly string[],
): { n: number; exact: boolean } {
  const own = listings.get(listingId(subject, f.prefix));
  if (own && !own.error) return { n: own.entries.length, exact: isComplete(own) };
  return { n: f.count, exact: !parentPartial.includes(f.prefix) };
}

// A note row (loading, clipped, empty) indents with the rows it follows.
function noteStyle(depth: number): CSSProperties {
  return { "--etree-depth": depth } as CSSProperties;
}
