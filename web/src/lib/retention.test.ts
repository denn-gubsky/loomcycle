import { describe, expect, it } from "vitest";
import {
  ageText,
  countMeaning,
  effectLabel,
  exportMisconfigured,
  familyEffect,
  retentionFamilies,
  rowEffect,
} from "./retention";

describe("familyEffect", () => {
  it("names what each mode does", () => {
    expect(familyEffect("off")).toBe("inert");
    expect(familyEffect("prune")).toBe("deletes");
    expect(familyEffect("export+prune")).toBe("exports-then-deletes");
  });

  it("treats an unknown mode as inert rather than as deleting", () => {
    // A mode this UI does not know must not be announced as destroying data. The safe
    // reading of an unknown is that we cannot say it deletes.
    expect(familyEffect("something-new")).toBe("inert");
    expect(familyEffect("")).toBe("inert");
  });
});

describe("countMeaning", () => {
  it("does not imply a deletion that will never happen", () => {
    // `purgeable` is computed regardless of mode. Shown beside an `off` family, a bare
    // count reads as a countdown to deletion.
    expect(countMeaning("off", 38)).toContain("this family is off");
    expect(countMeaning("off", 38)).not.toContain("will be removed");
  });

  it("says plainly when data IS about to go", () => {
    expect(countMeaning("prune", 38)).toContain("will be removed");
    expect(countMeaning("export+prune", 38)).toContain("will be removed");
  });

  it("distinguishes zero from absent", () => {
    // Zero means the age matched nothing; absent means the caller may not see counts at
    // all (a tenant operator), and inventing "0" for them would assert something the
    // server did not say.
    expect(countMeaning("prune", 0)).toBe("nothing matches the current age");
    expect(countMeaning("prune", undefined)).toBe("");
  });
});

describe("exportMisconfigured", () => {
  it("catches the combination that silently does nothing", () => {
    // export+prune with no export dir: the sweeper refuses the family, so the data is
    // neither exported nor pruned — and this report is the only place that shows.
    expect(exportMisconfigured("export+prune", "")).toBe(true);
    expect(exportMisconfigured("export+prune", undefined)).toBe(true);
    expect(exportMisconfigured("export+prune", "/var/exports")).toBe(false);
  });

  it("is not raised for families that do not export", () => {
    expect(exportMisconfigured("prune", "")).toBe(false);
    expect(exportMisconfigured("off", "")).toBe(false);
  });
});

describe("retentionFamilies", () => {
  const base = {
    defs_mode: "off",
    defs_max_age_ms: 0,
    defs_keep_last_n: 3,
    chats_mode: "prune",
    chats_max_age_ms: 30 * 86_400_000,
    chats_internal_max_age_ms: 7 * 86_400_000,
    mem_mode: "off",
    mem_max_age_ms: 0,
    mem_content_mode: "off",
    mem_content_max_age_ms: 0,
    empty_dossier_mode: "off",
    empty_dossier_max_age_ms: 0,
  };

  it("lists the six families with the internal-chat age and the chats mode", () => {
    const f = retentionFamilies(base);
    expect(f.map((x) => x.key)).toEqual([
      "defs",
      "chats",
      "chats_internal",
      "mem",
      "mem_content",
      "empty_dossier",
    ]);
    expect(f[2]).toMatchObject({ mode: "prune", maxAgeMs: 7 * 86_400_000 });
    expect(f[0]!.keepLastN).toBe(3);
  });

  it("leaves every count out when the report carries none (not an admin)", () => {
    expect(
      retentionFamilies(base).every((x) => x.purgeable === undefined),
    ).toBe(true);
  });

  it("sums the definition types into the definition-versions count", () => {
    const f = retentionFamilies({
      ...base,
      purgeable: { chats: 4, chats_internal: 1, agent: 3, skill: 2 },
    });
    expect(f[0]).toMatchObject({
      purgeable: 5,
      byType: { agent: 3, skill: 2 },
    });
    expect(f[1]!.purgeable).toBe(4);
    expect(f[2]!.purgeable).toBe(1);
    expect(f[3]!.purgeable).toBeUndefined();
  });
});

describe("effectLabel / ageText", () => {
  it("names what the mode does, and keeps an unknown mode's own name", () => {
    expect(effectLabel("prune")).toBe("deletes");
    expect(effectLabel("export+prune")).toBe("exports");
    expect(effectLabel("off")).toBe("off");
    expect(effectLabel("archive")).toBe("archive");
  });
  it("reads an age in whole days, and none as a dash", () => {
    expect(ageText(14 * 86_400_000)).toBe("14d");
    expect(ageText(0)).toBe("—");
  });
});

describe("rowEffect", () => {
  it("reads internal chats as deleting under export+prune, since that pass never exports", () => {
    const f = retentionFamilies({
      defs_mode: "off",
      defs_max_age_ms: 0,
      defs_keep_last_n: 0,
      chats_mode: "export+prune",
      chats_max_age_ms: 1,
      chats_internal_max_age_ms: 1,
      mem_mode: "off",
      mem_max_age_ms: 0,
      mem_content_mode: "off",
      mem_content_max_age_ms: 0,
      empty_dossier_mode: "off",
      empty_dossier_max_age_ms: 0,
    });
    expect(rowEffect(f[1]!)).toBe("exports-then-deletes");
    expect(rowEffect(f[2]!)).toBe("deletes");
    expect(effectLabel(f[2]!.mode, rowEffect(f[2]!))).toBe("deletes");
  });
});
