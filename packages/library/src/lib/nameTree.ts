import type { LibraryEntry } from "../types";

// The Library's names as a prefix tree: "chat/high" sits in the folder "chat/",
// "doc/review/strict" in "doc/" › "review/". A name with no "/" is a leaf at the
// root. Folders come before leaves at each level, each sorted by name; a folder
// counts every entry under it.

export interface NameFolder {
  kind: "folder";
  // The folder's path with its trailing "/", e.g. "doc/review/".
  path: string;
  // The last segment, e.g. "review".
  label: string;
  count: number;
  children: NameNode[];
}

export interface NameLeaf {
  kind: "leaf";
  entry: LibraryEntry;
  // The part of the name after its folder's path.
  label: string;
}

export type NameNode = NameFolder | NameLeaf;

export function buildNameTree(entries: LibraryEntry[]): NameNode[] {
  const root: NameFolder = { kind: "folder", path: "", label: "", count: 0, children: [] };
  for (const e of entries) {
    const parts = e.name.split("/");
    let folder = root;
    folder.count++;
    for (let i = 0; i < parts.length - 1; i++) {
      // An empty segment ("a//b", a leading "/") stays in the leaf's label, so no
      // name is lost or merged.
      if (parts[i] === "") {
        parts.splice(i, 2, `${parts[i]}/${parts[i + 1]}`);
        i--;
        continue;
      }
      const path = parts.slice(0, i + 1).join("/") + "/";
      let next = folder.children.find((c): c is NameFolder => c.kind === "folder" && c.path === path);
      if (!next) {
        next = { kind: "folder", path, label: parts[i]!, count: 0, children: [] };
        folder.children.push(next);
      }
      next.count++;
      folder = next;
    }
    folder.children.push({ kind: "leaf", entry: e, label: parts[parts.length - 1]! });
  }
  const sort = (nodes: NameNode[]) => {
    nodes.sort((a, b) => {
      if (a.kind !== b.kind) return a.kind === "folder" ? -1 : 1;
      return a.label.localeCompare(b.label);
    });
    for (const n of nodes) if (n.kind === "folder") sort(n.children);
  };
  sort(root.children);
  return root.children;
}

// foldersOf lists the folder paths that lead to a name ("doc/review/strict" →
// "doc/", "doc/review/"): the folders to open so it is visible.
export function foldersOf(name: string): string[] {
  const parts = name.split("/");
  const out: string[] = [];
  for (let i = 1; i < parts.length; i++) {
    if (parts[i - 1] === "") continue;
    out.push(parts.slice(0, i).join("/") + "/");
  }
  return out;
}
