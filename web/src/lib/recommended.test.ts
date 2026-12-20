import { describe, expect, it } from "vitest";
import { recommendedBand } from "./recommended";

describe("recommendedBand", () => {
  it.each([
    [0, "none"],
    [0.01, "slight"],
    [0.49, "slight"],
    [0.5, "good"],
    [0.89, "good"],
    [0.9, "strong"],
    [1, "strong"],
    [Number.NaN, "none"],
  ])("puts %f in %s", (level, band) => {
    expect(recommendedBand({ A: level }, "A")).toBe(band);
  });

  it("leaves an option with no level unmarked, whatever its text is", () => {
    expect(recommendedBand(undefined, "A")).toBe("none");
    expect(recommendedBand({ A: 1 }, "B")).toBe("none");
    expect(recommendedBand({ A: 1 }, "constructor")).toBe("none");
  });
});
