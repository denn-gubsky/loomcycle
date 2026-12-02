import type { MemoryEmbeddingMeta, MemoryEntriesResponse, MemoryEntry } from "../types";
import { keyFolder } from "./keyTree";

// A folder's keys, read a page (≤1000 keys, in key order) at a time with the
// server's `after` cursor.
//
// One prefix often dominates a subject (1,500 `cache:` keys beside a handful
// of others), so a plain first page would show that one group and nothing
// after it. When a page is cut off inside a group, the next request skips
// PAST that group (`after = <group prefix> + U+FFFF`) so its later siblings
// appear in the same folder; the group itself is marked partial (an "N+"
// count) and is read in full when it is opened. A page cut off on a plain key
// just reads on from the server's `next_after`.

// AUTO_FOLLOW bounds the skip-past requests one open (or one "load more")
// makes after its first page, so a folder of thousands of groups costs a few
// requests per click rather than a crawl of the whole keyspace.
export const AUTO_FOLLOW = 5;

// Sorts after every key under a prefix (in UTF-16 order, which is the order
// the tree compares keys in).
const PAST_GROUP = "￿";

export interface PagedListing {
  // Every key read so far under the listing's request prefix, in key order.
  entries: MemoryEntry[];
  meta: Record<string, MemoryEmbeddingMeta>;
  // Folder prefixes whose keys were cut off by a page boundary: their count
  // is a floor.
  partial: string[];
  // Keys remain after `next` that have not been read.
  more: boolean;
  // Where the next read starts; undefined when there is none.
  next?: string;
  // The server did not honour `after` (an older client or runtime): reading
  // on would only repeat the same page, so the listing stops here.
  stalled: boolean;
  // Requests made, and "load more"s asked for, so a refresh can replay them.
  pages: number;
  loads: number;
}

export type FetchPage = (after: string | undefined) => Promise<MemoryEntriesResponse>;

// complete is true when the listing holds every key under its prefix.
export function isComplete(l: PagedListing): boolean {
  return !l.more && l.partial.length === 0;
}

// readPages reads the first page (start null) or continues a listing, making
// at most 1 + AUTO_FOLLOW requests. It follows on automatically only past a
// group that a page boundary cut, and only while each page brings a group the
// listing did not have.
export async function readPages(
  fetchPage: FetchPage,
  base: string,
  start: PagedListing | null,
  follow: number = AUTO_FOLLOW,
): Promise<PagedListing> {
  let st = start;
  for (let i = 0; i <= follow; i++) {
    if (st && (!st.more || st.stalled || st.next === undefined)) break;
    const after = st ? st.next : undefined;
    const resp = await fetchPage(after);
    const step = merge(st, resp, after, base);
    st = step.listing;
    if (!st.more || st.stalled || !step.skipped || !step.newGroup) break;
  }
  return st!;
}

function merge(
  prev: PagedListing | null,
  resp: MemoryEntriesResponse,
  after: string | undefined,
  base: string,
): { listing: PagedListing; skipped: boolean; newGroup: boolean } {
  const got = resp.entries ?? [];
  const pages = (prev?.pages ?? 0) + 1;
  const loads = prev?.loads ?? 0;
  // A server that ignored `after` sends keys at or before it — the first page
  // again. Keep what is already read and stop.
  if (prev && after !== undefined && got.some((e) => e.key <= after)) {
    return { listing: { ...prev, stalled: true, pages }, skipped: false, newGroup: false };
  }
  const seen = new Set((prev?.entries ?? []).map((e) => groupOf(e.key, base)));
  const newGroup = got.some((e) => !seen.has(groupOf(e.key, base)));
  const byKey = new Map((prev?.entries ?? []).map((e) => [e.key, e]));
  for (const e of got) byKey.set(e.key, e);
  const entries = [...byKey.values()].sort((a, b) => (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
  const meta = { ...(prev?.meta ?? {}), ...(resp.embedding_metadata ?? {}) };
  const partial = [...(prev?.partial ?? [])];

  if (!resp.truncated) {
    return {
      listing: { entries, meta, partial, more: false, next: undefined, stalled: false, pages, loads },
      skipped: false,
      newGroup,
    };
  }
  const last = got[got.length - 1];
  const cut = last ? keyFolder(last.key, base) : null;
  if (cut && !partial.includes(cut)) partial.push(cut);
  // The server's next_after is the last key it READ, which can lie past the
  // last key it returned (rows the caller may not see are dropped after the
  // read); everything up to it is spent, so never start before it.
  const next = maxKey(cut ? cut + PAST_GROUP : undefined, resp.next_after ?? last?.key);
  const stalled = next === undefined || (after !== undefined && next <= after);
  return {
    listing: { entries, meta, partial, more: true, next, stalled, pages, loads },
    skipped: cut !== null,
    newGroup,
  };
}

// groupOf names the group a key falls in at a level: its folder, or itself.
function groupOf(key: string, base: string): string {
  return keyFolder(key, base) ?? key;
}

function maxKey(a: string | undefined, b: string | undefined): string | undefined {
  if (a === undefined) return b;
  if (b === undefined) return a;
  return a > b ? a : b;
}
