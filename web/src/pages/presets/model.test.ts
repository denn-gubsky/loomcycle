import { describe, expect, it } from "vitest";
import { ENV_UNIT, groupUnits, lineCount, selectHint, unitLabel } from "./model";

describe("groupUnits", () => {
  it("puts presets, then bundles, then newer kinds, then the env template, each sorted", () => {
    const g = groupUnits([
      { name: "server", kind: "preset", description: "" },
      { name: "chat", kind: "bundle", description: "" },
      { name: "base", kind: "preset", description: "" },
      { name: "x", kind: "overlay", description: "" },
    ]);
    expect(g.map((x) => [x.label, x.units.map((u) => u.name)])).toEqual([
      ["presets", ["base", "server"]],
      ["bundles", ["chat"]],
      ["overlays", ["x"]],
      ["env template", [ENV_UNIT]],
    ]);
  });
  it("still offers the env template when the server lists no unit", () => {
    expect(groupUnits([]).map((g) => g.key)).toEqual(["env"]);
  });
});

describe("selectHint / unitLabel / lineCount", () => {
  it("selects a preset alone and a bundle after base", () => {
    expect(selectHint({ name: "personal", kind: "preset", description: "" })).toBe("presets: [personal]");
    expect(selectHint({ name: "chat", kind: "bundle", description: "" })).toBe("presets: [base, chat]");
    expect(selectHint({ name: ENV_UNIT, kind: "env", description: "" })).toBeNull();
  });
  it("names the env template by its file", () => {
    expect(unitLabel(ENV_UNIT)).toBe(".env.insecure.example");
    expect(unitLabel("base")).toBe("base");
  });
  it("counts lines with or without a trailing newline", () => {
    expect(lineCount("")).toBe(0);
    expect(lineCount("a\nb\n")).toBe(2);
    expect(lineCount("a\nb")).toBe(2);
  });
});
