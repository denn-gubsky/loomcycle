import { describe, expect, it } from "vitest";
import type { DefRow } from "../../api";
import { familyFromPath, matchesName, newestFirst, shownVersion, toEntries } from "./model";

const row = (version: number, over: Partial<DefRow> = {}): DefRow => ({
  def_id: `def_${version}`,
  name: "hook",
  version,
  created_at: "",
  ...over,
});

describe("familyFromPath", () => {
  it("opens the family an address names, the document sources included", () => {
    expect(familyFromPath("/integrations/webhooks")).toBe("webhooks");
    expect(familyFromPath("/ui/integrations/document-sources")).toBe("document-sources");
    expect(familyFromPath("/integrations/a2a-agents/")).toBe("a2a-agents");
  });
  it("opens none for the bare page or an unknown family", () => {
    expect(familyFromPath("/integrations")).toBeUndefined();
    expect(familyFromPath("/integrations/nope")).toBeUndefined();
  });
});

describe("toEntries", () => {
  it("keys a name per tenant and sorts by name, then tenant", () => {
    const e = toEntries("webhooks", [
      { name: "b", version_count: 1, latest_version: 1, last_updated: "", tenant_id: "t2" },
      { name: "a", version_count: 1, latest_version: 1, last_updated: "" },
      { name: "b", version_count: 2, latest_version: 2, last_updated: "", tenant_id: "t1" },
    ]);
    expect(e.map((x) => x.key)).toEqual(["webhooks::a", "webhooks:t1:b", "webhooks:t2:b"]);
    expect(toEntries("webhooks", undefined)).toEqual([]);
  });
  it("filters on a trimmed name, ignoring case", () => {
    const [e] = toEntries("webhooks", [{ name: "GitHub-push", version_count: 1, latest_version: 1, last_updated: "" }]);
    expect(matchesName(e!, " github ")).toBe(true);
    expect(matchesName(e!, "slack")).toBe(false);
  });
});

describe("shownVersion", () => {
  it("opens on the active version", () => {
    expect(shownVersion([row(1), row(2), row(3)], "def_2")?.version).toBe(2);
  });
  it("without one, opens on the newest not retired, else the newest", () => {
    expect(shownVersion([row(1), row(2), row(3, { retired: true })])?.version).toBe(2);
    expect(shownVersion([row(1, { retired: true }), row(2, { retired: true })])?.version).toBe(2);
    expect(shownVersion([])).toBeUndefined();
  });
  it("lists versions newest first without reordering its input", () => {
    const rows = [row(1), row(3), row(2)];
    expect(newestFirst(rows).map((r) => r.version)).toEqual([3, 2, 1]);
    expect(rows.map((r) => r.version)).toEqual([1, 3, 2]);
  });
});
