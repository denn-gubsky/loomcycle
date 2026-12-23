import { describe, expect, it } from "vitest";
import type { ModelConfigLayer, ModelConfigView } from "../../api";
import {
  changedPaths,
  hideEntry,
  mergePatch,
  rebase,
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
const m = (model: string) => ({ provider: "p", model });

describe("viewOf", () => {
  it.each(cases.map((c) => [c.name, c] as const))("shows what the server makes of %s", (_, c) => {
    expect(viewOf(c.inherited, c.layer, "tenant")).toEqual(c.effective);
  });
});

describe("a hidden alias", () => {
  it("shows as gone in the lists that name it", () => {
    const v = viewOf(view, { hide: { models: ["fast"] } }, "tenant");
    expect(v.tiers.middle!.candidates[0]).toEqual({ alias: "fast" });
    expect(v.user_tiers.default!.tiers.low!.candidates).toEqual([{ alias: "fast" }]);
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
    const edited = setPrice(setDefaults(setList(hideEntry({}, "models", "slow"), at, [{ provider: "p", model: "m" }], true), { alias: "fast" }), "p/m", { input: 1 });
    const undone = setPrice(setDefaults(setList(resetEntry(edited, "models", "slow"), at, null, true), null), "p/m", null);
    expect(undone).toEqual({});
    expect(setUserTier(setUserTier({}, "default", { retry_attempts: 3 }, true), "default", { retry_attempts: undefined }, true)).toEqual({});
  });

  it("carries over to a revision someone else saved, beside their change", () => {
    const x = { provider: "p", model: "m" };
    expect(rebase({ tiers: { low: ["a"] } }, { tiers: { low: ["b"] } }, { tiers: { low: ["a"], high: ["c"] }, models: { x } })).toEqual({
      tiers: { low: ["b"], high: ["c"] },
      models: { x },
    });
  });

  it.each<[string, ModelConfigLayer, ModelConfigLayer, ModelConfigLayer, ModelConfigLayer]>([
    ["a block's last entry taken out", { models: { mine: m("1") } }, {}, { models: { mine: m("1"), theirs: m("2") } }, { models: { theirs: m("2") } }],
    ["a hidden name", {}, { hide: { models: ["mine"] } }, { hide: { models: ["theirs"] } }, { hide: { models: ["mine", "theirs"] } }],
    ["a name shown again", { hide: { models: ["a", "b"] } }, { hide: { models: ["b"] } }, { hide: { models: ["a", "b", "c"] } }, { hide: { models: ["b", "c"] } }],
    ["a user tier's last list", { user_tiers: { pro: { tiers: { low: ["a"] } } } }, { user_tiers: { pro: {} } }, { user_tiers: { pro: { tiers: { low: ["a"], high: ["b"] } } } }, { user_tiers: { pro: { tiers: { high: ["b"] } } } }],
    ["a user tier taken out", { user_tiers: { pro: { retry_attempts: 1 } } }, {}, { user_tiers: { pro: { retry_attempts: 1 }, max: {} } }, { user_tiers: { max: {} } }],
    ["a new user tier", {}, { user_tiers: { pro: {} } }, { user_tiers: { max: {} } }, { user_tiers: { pro: {}, max: {} } }],
    ["an alias both changed, whole", { models: { a: m("1") } }, { models: { a: m("2") } }, { models: { a: { provider: "q", model: "1" } } }, { models: { a: m("2") } }],
    ["everything reset", { models: { a: m("1") }, tiers: { low: ["a"] } }, {}, { models: { a: m("1") }, tiers: { low: ["a"] }, defaults: { model: "a" } }, { defaults: { model: "a" } }],
    ["nothing", { models: { a: m("1") } }, { models: { a: m("1") } }, { user_tiers: { max: {} } }, { user_tiers: { max: {} } }],
  ])("keeps what someone else saved beside %s", (_, base, mine, fresh, want) => {
    expect(rebase(base, mine, fresh)).toEqual(want);
  });

  it("keeps the layer's own user tier when its last list is reset", () => {
    const l: ModelConfigLayer = { user_tiers: { pro: { tiers: { low: ["fast"] } } } };
    const reset = setList(l, { userTier: "pro", tier: "low" }, null, false);
    expect(reset).toEqual({ user_tiers: { pro: {} } });
    expect(mergePatch(l, reset)).toEqual({ user_tiers: { pro: { tiers: null } } });
  });

  it("declares a user tier with an empty entry", () => {
    const l = setUserTier({}, "pro", {}, false);
    expect(l).toEqual({ user_tiers: { pro: {} } });
    expect(changedPaths({}, l)).toEqual(["user_tiers.pro"]);
  });

  it("counts entries, not fields of the document", () => {
    const l = setList(setAlias({}, "x", "p", "m"), { userTier: "", tier: "low" }, [{ alias: "x", provider: "p", model: "m" }], false);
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
    const l = setList({}, { userTier: "", tier: "high" }, view.tiers.high!.candidates, false);
    // The yaml says {provider: secondary, model: any}, and "any" names no provider.
    expect(l.tiers!.high).toEqual(["slow", { provider: "secondary", model: "any" }]);
  });
});
