// How much an agent recommends an option of its question (RFC IQ): a level
// from 0.0 to 1.0 by the option's text, shown as one of four bands. The same
// edges are used by the chat bridges and loomboard, so one question looks
// alike everywhere.

export type RecommendedLevels = Record<string, number>;

export type RecommendedBand = "strong" | "good" | "slight" | "none";

// recommendedBand is the band of one option; an option with no level, or with
// one that is not a number, is unmarked.
export function recommendedBand(levels: RecommendedLevels | undefined, option: string): RecommendedBand {
  const level = levels && Object.hasOwn(levels, option) ? levels[option] : 0;
  if (typeof level !== "number" || !(level > 0)) return "none";
  if (level >= 0.9) return "strong";
  if (level >= 0.5) return "good";
  return "slight";
}
