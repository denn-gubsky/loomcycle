import type { CSSProperties, ReactNode } from "react";
import type { MemoryEmbeddingMeta, MemoryEntry, MemoryScopeIDSummary } from "../types";
import { countLabel, formatCount, keyLevel, leafName, requestPrefix, type KeyLevel } from "../lib/keyTree";
import { setTime } from "../lib/entryTime";
import { MvIcon, TreeCount, TreeItem, treeKeyDown } from "./Pane";

// EntriesTree draws the Entries pane's one tree: the scope's subjects at the
// top level, each opening onto its keys grouped by prefix (lib/keyTree). It
// only draws — the listings, what is open and what is selected live in
// MemoryConsole, which fetches a folder's listing when the tree asks for one.

// A loaded listing of one (subject, prefix): the server's answer, as is.
export interface Listing {
  entries: MemoryEntry[];
  truncated: boolean;
  meta: Record<string, MemoryEmbeddingMeta>;
  error?: string;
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

export const listingId = (subject: string, prefix: string) => `${subject}\u0000${prefix}`;
export const subjectNode = (subject: string) => `s\u0000${subject}`;
export const folderNode = (subject: string, prefix: string) => `f\u0000${subject}\u0000${prefix}`;

// A level is drawn from its own listing when it has one, else from a COMPLETE
// listing of an ancestor (which holds every key under it). Otherwise it needs a
// fetch of `need`.
export type Resolved =
  | { kind: "ready"; level: KeyLevel; truncated: boolean; meta: Record<string, MemoryEmbeddingMeta>; error?: string }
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
  const own = listings.get(listingId(subject, req));
  if (own) {
    return {
      kind: "ready",
      level: keyLevel(own.entries, folderPrefix),
      truncated: own.truncated,
      meta: own.meta,
      error: own.error,
    };
  }
  const head = `${subject}\u0000`;
  for (const [id, l] of listings) {
    if (!id.startsWith(head) || l.truncated || l.error) continue;
    if (!req.startsWith(id.slice(head.length))) continue;
    return {
      kind: "ready",
      level: keyLevel(
        l.entries.filter((e) => e.key.startsWith(req)),
        folderPrefix,
      ),
      truncated: false,
      meta: l.meta,
    };
  }
  return { kind: "missing", need: listingId(subject, req) };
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
    const req = requestPrefix(prefix, filter);
    const r = resolveLevel(listings, subject, prefix, filter);
    if (r.kind === "missing") {
      missing.add(r.need);
      return;
    }
    if (r.kind !== "ready") return;
    if (req !== null && listings.has(listingId(subject, req))) used.add(listingId(subject, req));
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
  emptyText: string;
}

export default function EntriesTree(props: EntriesTreeProps) {
  const { subjects, listings, expanded, filter, selection, onToggle, onSelect, emptyText } = props;
  if (subjects.length === 0) return <div className="mv-tree-empty">{emptyText}</div>;

  const renderLevel = (subject: string, prefix: string, depth: number): ReactNode => {
    const r = resolveLevel(listings, subject, prefix, filter);
    if (r.kind === "outside") return [];
    if (r.kind === "missing") {
      return (
        <li role="none" className="mv-tree-note" style={noteStyle(depth)}>
          loading…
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
      // Once a folder's own listing is in, its count is that listing's — exact
      // when the listing was complete, however the parent's was clipped.
      const req = requestPrefix(f.prefix, filter);
      const own = req === null ? undefined : listings.get(listingId(subject, req));
      const n = own && !own.error ? own.entries.length : f.count;
      const exact = own && !own.error ? !own.truncated : !r.truncated;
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
          name={f.name || "(empty)"}
          title={f.prefix}
          count={<TreeCount text={formatCount(n, exact)} label={countLabel(n, exact)} />}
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
                    title={`embedded with ${emb.provider}/${emb.model}, dim=${emb.dimension}`}
                  >
                    emb
                  </span>
                )}
                {expires && (
                  <span className="mv-mark mv-mark-ttl" title={`expires ${expires}`}>
                    ttl
                  </span>
                )}
              </span>
            )
          }
        />,
      );
    }
    if (r.truncated) {
      rows.push(
        <li key="more" role="none" className="mv-tree-note" style={noteStyle(depth)}>
          more keys not shown — narrow with the filter
        </li>,
      );
    }
    if (rows.length === 0) {
      rows.push(
        <li key="none" role="none" className="mv-tree-note" style={noteStyle(depth)}>
          {filter ? "no keys match the filter" : "no keys"}
        </li>,
      );
    }
    return rows;
  };

  return (
    <ul className="etree" role="tree" aria-label="Memory entries" onKeyDown={treeKeyDown}>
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
            count={count && <TreeCount text={formatCount(count.n, count.exact)} label={countLabel(count.n, count.exact)} />}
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
  return { n: l.entries.length, exact: !l.truncated };
}

// A note row (loading, clipped, empty) indents with the rows it follows.
function noteStyle(depth: number): CSSProperties {
  return { "--etree-depth": depth } as CSSProperties;
}
