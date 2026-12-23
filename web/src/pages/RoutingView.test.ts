import { describe, expect, it } from "vitest";
import type { RoutingResponse, RoutingTier } from "../api";
import { mediaDot, providerUses, runsNow, tierRank } from "./routing/cards";

const tier = (cascade: RoutingTier["cascade"]): RoutingTier => ({ tier: "low", cascade });

describe("runsNow", () => {
  it("is the selected candidate", () => {
    expect(
      runsNow(tier([
        { provider: "a", model: "m1", primary: true, available: false },
        { provider: "b", model: "m2", primary: false, available: true, selected: true },
      ]))?.model,
    ).toBe("m2");
  });
  it("is nothing when availability is reported and none is available", () => {
    expect(runsNow(tier([{ provider: "a", model: "m1", primary: true, available: false }]))).toBeUndefined();
  });
  it("is the configured top when no availability is reported", () => {
    expect(runsNow(tier([{ provider: "b", model: "m2", primary: false }, { provider: "a", model: "m1", primary: true }]))?.model).toBe("m1");
    expect(runsNow(tier([]))).toBeUndefined();
  });
});

describe("providerUses and tierRank", () => {
  it("lists every cascade a provider appears in, marking the selected ones", () => {
    const resp: RoutingResponse = {
      generated_at: "",
      admin: true,
      user_tiers: [
        { name: "", tiers: [{ tier: "low", cascade: [{ provider: "anthropic", model: "haiku", primary: true, selected: true }] }] },
        { name: "free", tiers: [{ tier: "high", cascade: [{ provider: "openai", model: "gpt", primary: true }, { provider: "anthropic", model: "opus", primary: false }] }] },
      ],
    };
    expect(providerUses(resp, "anthropic")).toEqual([
      { userTier: "", tier: "low", model: "haiku", selected: true },
      { userTier: "free", tier: "high", model: "opus", selected: false },
    ]);
    expect(providerUses(resp, "gemini")).toEqual([]);
  });
  it("orders low, middle, high, then anything else", () => {
    expect(["custom", "high", "low", "middle"].sort((a, b) => tierRank(a) - tierRank(b))).toEqual(["low", "middle", "high", "custom"]);
  });
});

describe("mediaDot", () => {
  const p = { name: "photo", makes: "picture", provider: "a", model: "m" };
  it("says nothing about a provider that was never probed", () => {
    expect(mediaDot(p)).toBeUndefined();
  });
  it("is amber for an unlisted model, which is still called", () => {
    expect(mediaDot({ ...p, reachable: true, listed: false })).toBe("warn");
  });
  it("is green for a reachable provider, with or without a model list", () => {
    expect(mediaDot({ ...p, reachable: true, listed: true })).toBe("up");
    expect(mediaDot({ ...p, reachable: true })).toBe("up");
  });
  it("is red for an unreachable provider", () => {
    expect(mediaDot({ ...p, reachable: false })).toBe("down");
  });
});
