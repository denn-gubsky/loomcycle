import { recommendedBand, type RecommendedLevels } from "../lib/recommended";
import { useRunsT, type RunsT } from "../i18n/runs";

// The class and tooltip an option's button gets from its level (RFC IQ). An
// unmarked option gets neither, so it is drawn as it always was.
export function optionMarkProps(t: RunsT, levels: RecommendedLevels | undefined, option: string): { className: string; title?: string } {
  const band = recommendedBand(levels, option);
  if (band === "none") return { className: "" };
  return { className: ` rec-${band}`, title: t("runs.answer.recommendedLevel", { level: String(levels![option]) }) };
}

// OptionMark is the text beside a marked option: colour alone would not reach
// a person who cannot tell the colours apart, or a screen reader.
export function OptionMark({ levels, option }: { levels?: RecommendedLevels; option: string }) {
  const t = useRunsT();
  const band = recommendedBand(levels, option);
  if (band !== "strong" && band !== "good") return null;
  return <span className="rec-label">{band === "strong" ? t("runs.answer.recommended") : t("runs.answer.acceptable")}</span>;
}
