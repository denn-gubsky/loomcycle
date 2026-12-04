import type { MemoryEntry } from "../types";
import { englishT, type MvT } from "../i18n/text";

// The Entries tree groups a subject's keys into folders by their separators, so
// a subject with thousands of `doc.chunk:<id>` keys reads as one folder instead
// of a wall of near-identical rows. Keys use both `:` (namespaces such as
// `doc.chunk:`) and `/` (path-like keys such as `memory/fact/x`), so both split.
//
// The server lists by prefix with a row cap and no counts, so every level is
// built from whatever one listing returned. A folder's prefix keeps its trailing
// separator: listing `doc.chunk:` cannot also match a sibling key `doc.chunks`.
const SEP = /[:/]/;

export interface KeyFolder {
  // The segment shown on the row ("" when two separators are adjacent).
  name: string;
  // Every key under the folder starts with this; it ends in the separator.
  prefix: string;
  // Keys under the folder in the listing it was built from.
  count: number;
}

export interface KeyLevel {
  folders: KeyFolder[];
  leaves: MemoryEntry[];
}

// keyLevel builds the children of the folder at `base` ("" for a subject's top
// level) from a listing. Keys outside `base` are ignored, so a broader listing
// (an ancestor's) builds a deeper level just as well.
export function keyLevel(entries: readonly MemoryEntry[], base: string): KeyLevel {
  const folders = new Map<string, KeyFolder>();
  const leaves: MemoryEntry[] = [];
  for (const e of entries) {
    if (!e.key.startsWith(base)) continue;
    const rest = e.key.slice(base.length);
    const m = SEP.exec(rest);
    if (!m) {
      leaves.push(e);
      continue;
    }
    const prefix = base + rest.slice(0, m.index + 1);
    const f = folders.get(prefix);
    if (f) f.count++;
    else folders.set(prefix, { name: rest.slice(0, m.index), prefix, count: 1 });
  }
  return {
    folders: [...folders.values()].sort((a, b) => cmp(a.prefix, b.prefix)),
    leaves: leaves.sort((a, b) => cmp(a.key, b.key)),
  };
}

// keyFolder is the prefix of the folder a key sits in at the level `base`, or
// null when the key is a leaf there.
export function keyFolder(key: string, base: string): string | null {
  if (!key.startsWith(base)) return null;
  const rest = key.slice(base.length);
  const m = SEP.exec(rest);
  return m ? base + rest.slice(0, m.index + 1) : null;
}

// leafName is what a key's row shows: its last segment. A key that ends in a
// separator has an empty last segment, so it shows whole rather than blank.
export function leafName(key: string, base: string): string {
  return key.slice(base.length) || key;
}

// keyPath splits a key into its folder prefixes and the leaf, for the detail
// header's breadcrumb: `memory/fact/x` → folders memory/, memory/fact/; leaf x.
export function keyPath(key: string): { folders: KeyFolder[]; leaf: string } {
  const folders: KeyFolder[] = [];
  let base = "";
  for (;;) {
    const rest = key.slice(base.length);
    const m = SEP.exec(rest);
    if (!m) return { folders, leaf: leafName(key, base) };
    const prefix = base + rest.slice(0, m.index + 1);
    folders.push({ name: rest.slice(0, m.index), prefix, count: 0 });
    base = prefix;
  }
}

// parentPrefix is the folder a folder sits in ("" for a top-level folder):
// `memory/fact/` → `memory/`, `doc.chunk:` → "".
export function parentPrefix(prefix: string): string {
  const inner = prefix.slice(0, -1);
  for (let i = inner.length - 1; i >= 0; i--) {
    if (SEP.test(inner[i])) return inner.slice(0, i + 1);
  }
  return "";
}

// requestPrefix is the prefix to list a folder with while the operator's
// filter is set: the narrower of the two. null means the folder lies outside
// the filter (it cannot be reached from a filtered listing, but be explicit).
export function requestPrefix(folderPrefix: string, filter: string): string | null {
  if (filter.startsWith(folderPrefix)) return filter || folderPrefix;
  if (folderPrefix.startsWith(filter)) return folderPrefix;
  return null;
}

// A count is only exact when the listing it came from was complete; a clipped
// listing gives a floor, shown as "N+", never a number that looks exact.
// `num` is the locale's number formatter (useFormat().number); the default is
// the en-US grouping the console has always shown.
export function formatCount(n: number, exact: boolean, num: (n: number) => string = enNumber): string {
  return num(n) + (exact ? "" : "+");
}

// countLabel says what a count counts. A floor stays plural in English ("1+
// keys"): it is "at least one", not one.
export function countLabel(n: number, exact: boolean, noun: "keys" | "subjects" = "keys", t: MvT = englishT): string {
  const key = noun === "keys" ? (exact ? "count.keys" : "count.keysFloor") : exact ? "count.subjects" : "count.subjectsFloor";
  return t(key, { count: n });
}

const enNumber = (n: number) => n.toLocaleString("en-US");

function cmp(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}
