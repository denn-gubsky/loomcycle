import { describe, expect, it } from "vitest";
import type { LibraryEntry } from "../types";
import { buildNameTree, foldersOf, type NameFolder, type NameNode } from "./nameTree";

const e = (name: string): LibraryEntry => ({ name, source: "dynamic-only", in_static: false, in_substrate: true, version_count: 1 }) as LibraryEntry;

const shape = (nodes: NameNode[]): unknown =>
  nodes.map((n) => (n.kind === "folder" ? { [n.path]: [n.count, shape(n.children)] } : n.label));

describe("buildNameTree", () => {
  it("groups names by their / prefix, folders first, each level sorted, with counts", () => {
    const t = buildNameTree([e("chat/medium"), e("solo"), e("chat/high"), e("doc/review/strict"), e("doc/ingest"), e("alpha")]);
    expect(shape(t)).toEqual([
      { "chat/": [2, ["high", "medium"]] },
      { "doc/": [2, [{ "doc/review/": [1, ["strict"]] }, "ingest"]] },
      "alpha",
      "solo",
    ]);
  });
  it("keeps a name with an empty segment whole rather than merging it", () => {
    const t = buildNameTree([e("a//b")]);
    const a = t[0] as NameFolder;
    expect(a.path).toBe("a/");
    expect(a.children.map((n) => (n.kind === "leaf" ? n.label : n.path))).toEqual(["/b"]);
  });
});

describe("foldersOf", () => {
  it("lists the folders above a name", () => {
    expect(foldersOf("doc/review/strict")).toEqual(["doc/", "doc/review/"]);
    expect(foldersOf("solo")).toEqual([]);
  });
});
