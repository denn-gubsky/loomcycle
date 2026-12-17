import { describe, expect, it } from "vitest";
import { parseExemplars, parseExportMeta, parseMembers, studioContext } from "./taxonomyDraft";

describe("taxonomyDraft", () => {
  it("TestParseMembers_ReadsBothSideTableShapes", () => {
    expect(parseMembers('["a","b"]')).toEqual(["a", "b"]);
    expect(parseMembers('[{"id":"a","margin":0.2},{"id":"b"}]')).toEqual(["a", "b"]);
    expect(parseMembers([{ id: "a" }, "b"])).toEqual(["a", "b"]);
    expect(parseMembers("not json")).toEqual([]);
    expect(parseMembers(null)).toEqual([]);
  });

  it("TestParseExportMeta_KeepsAHeadingInsideABodyAsBodyText", () => {
    const md = [
      "# Root",
      '<!-- loom: {"id":"r","fields":{"lens":"x"}} -->',
      "",
      "## A",
      '<!-- loom: {"id":"a","fields":{"key":"1"}} -->',
      "",
      "line one",
      "# not a chunk",
      "line two",
      "",
      "<!-- loom-edges:",
      "a -> b cites",
      "-->",
    ].join("\n");
    const m = parseExportMeta(md);
    expect([...m.keys()]).toEqual(["r", "a"]);
    expect(m.get("r")?.fields).toEqual({ lens: "x" });
    expect(m.get("a")?.body).toBe("line one\n# not a chunk\nline two");
  });

  it("TestParseExemplars_ReadsTheLoomDocLinks", () => {
    expect(parseExemplars("- [A](loom:doc/d1?scope=tenant) (0.9)\n- [B](loom:doc/d2?scope=tenant): brief")).toEqual([
      { documentId: "d1", title: "A" },
      { documentId: "d2", title: "B" },
    ]);
  });

  it("TestStudioContext_CapsTheSelectedDocuments", () => {
    const docs = Array.from({ length: 60 }, (_, i) => `d${i}`);
    const ctx = studioContext(null, { documents: docs, clusters: [] });
    expect(ctx).toContain("no draft is open");
    expect(ctx).toContain("d49 (and 10 more)");
    expect(ctx).not.toContain("d50,");
  });

  it("TestStudioContext_SaysADraftWithNoClustersHasNone", () => {
    const draft = {
      path: "/taxonomies/.drafts/empty",
      documentId: "doc1",
      lens: "purpose",
      clusters: [],
      byId: new Map(),
      levels: 0,
      loose: 653,
    };
    const ctx = studioContext(draft, { documents: [], clusters: [] });
    expect(ctx).toContain("(none: this draft has no clusters; all 653 documents are loose)");
  });
});
