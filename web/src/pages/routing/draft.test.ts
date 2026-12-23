import { describe, expect, it } from "vitest";
import type { ModelConfigLayer, ModelConfigView } from "../../api";
import {
  applyPatch,
  changedPaths,
  hideEntry,
  mergePatch,
  resetEntry,
  runList,
  setAlias,
  setDefaults,
  setList,
  setPrice,
  setUserTier,
  viewOf,
} from "./draft";
import fixture from "./views.fixture.json";

// Written by the server's own merge (internal/api/http/model_config_web_test.go).
const cases = fixture as unknown as { name: string; layer: ModelConfigLayer; inherited: ModelConfigView; effective: ModelConfigView }[];
const view = cases[0]!.inherited;

describe("viewOf", () => {
  it.each(cases.map((c) => [c.name, c] as const))("shows what the server makes of %s", (_, c) => {
    expect(viewOf(c.inherited, c.layer, "tenant")).toEqual(c.effective);
  });
});

describe("the draft's patch", () => {
  it("is null for what was taken out, and nothing for what is as stored", () => {
    const stored: ModelConfigLayer = { models: { a: { provider: "p", model: "1" }, b: { provider: "p", model: "2" } }, tiers: { low: ["a"] } };
    const draft = resetEntry(setAlias(stored, "b", "p", "3"), "models", "a");
    expect(mergePatch(stored, draft)).toEqual({ models: { a: null, b: { model: "3" } } });
    expect(mergePatch(stored, { tiers: { low: ["a"] }, models: { ...stored.models } })).toEqual({});
  });

  it("leaves no trace of an edit that was undone", () => {
    const at = { userTier: "default", tier: "high" };
    const edited = setPrice(setDefaults(setList(hideEntry({}, "models", "slow"), at, [{ provider: "p", model: "m" }], view), { alias: "fast" }), "p/m", { input: 1 });
    const undone = setPrice(setDefaults(setList(resetEntry(edited, "models", "slow"), at, null, view), null), "p/m", null);
    expect(undone).toEqual({});
    expect(setUserTier(setUserTier({}, "default", { retry_attempts: 3 }, true), "default", { retry_attempts: undefined }, true)).toEqual({});
  });

  it("carries over to a revision someone else saved, beside their change", () => {
    const patch = mergePatch({ tiers: { low: ["a"] } }, { tiers: { low: ["b"] } });
    expect(applyPatch({ tiers: { low: ["a"], high: ["c"] }, models: { x: { provider: "p", model: "m" } } }, patch)).toEqual({
      tiers: { low: ["b"], high: ["c"] },
      models: { x: { provider: "p", model: "m" } },
    });
  });

  it("declares a user tier with an empty entry", () => {
    const l = setUserTier({}, "pro", {}, false);
    expect(l).toEqual({ user_tiers: { pro: {} } });
    expect(changedPaths({}, l)).toEqual(["user_tiers.pro"]);
  });

  it("counts entries, not fields of the document", () => {
    const l = setList(setAlias({}, "x", "p", "m"), { userTier: "", tier: "low" }, [{ alias: "x", provider: "p", model: "m" }], {
      models: { x: { provider: "p", model: "m", source: "tenant" } },
    });
    expect(changedPaths({}, l)).toEqual(["models.x", "tiers.low"]);
  });
});

describe("runList", () => {
  const at = { userTier: "default", tier: "middle" };
  const names = (l: ReturnType<typeof runList>) => l?.candidates.map((c) => `${c.provider}/${c.model}`);

  it("leaves out of a borrowed list what the user tier's own order leaves out", () => {
    const v = viewOf(view, { user_tiers: { default: { provider_priority: ["secondary"] } } }, "tenant");
    expect(names(runList(view, at))).toEqual(["primary/model-a", "secondary/model-b"]);
    expect(names(runList(v, at))).toEqual(["secondary/model-b"]);
    expect(names(runList(v, { userTier: "", tier: "middle" }))).toHaveLength(2);
  });
});

describe("a list copied from the inherited one", () => {
  it("names an alias, but keeps the provider of an entry that puts another beside it", () => {
    const l = setList({}, { userTier: "", tier: "high" }, view.tiers.high!.candidates, view);
    // The yaml says {provider: secondary, model: any}, and "any" names no provider.
    expect(l.tiers!.high).toEqual(["slow", { provider: "secondary", model: "any" }]);
  });
});
