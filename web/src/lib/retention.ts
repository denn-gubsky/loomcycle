// Reading the retention report.
//
// THE MISLEADING NUMBER THIS EXISTS TO PREVENT. `purgeable` is a preview computed
// REGARDLESS OF MODE — it answers "how much would the current age settings match", not
// "how much is about to be deleted". A family set to `off` deletes nothing, and showing
// "38 purgeable" beside it reads as a countdown. The inverse is worse: a family set to
// `prune` with rows matching IS deleting data on the next sweep, and that deserves to
// look different from a preview.
//
// So a count is only ever rendered together with what its family's mode will actually do
// with it.
import { englishSystemT, type SystemT } from "../i18n/system";

export type RetentionMode = "off" | "prune" | "export+prune" | string;

export interface RetentionFamily {
  key: string;
  label: string;
  mode: RetentionMode;
  maxAgeMs: number;
  /** Preview count, when the caller is allowed to see one. */
  purgeable?: number;
}

export type FamilyEffect = "inert" | "deletes" | "exports-then-deletes";

// familyEffect says what this family's mode DOES, in the terms an operator cares about.
export function familyEffect(mode: RetentionMode): FamilyEffect {
  switch (mode) {
    case "prune":
      return "deletes";
    case "export+prune":
      return "exports-then-deletes";
    default:
      // Anything unrecognised is treated as inert. A future mode this UI does not know
      // must not be announced as deleting data — the safe reading of an unknown is that
      // we cannot say it deletes, and the raw mode string is shown alongside anyway.
      return "inert";
  }
}

// countMeaning is what a purgeable count means for THIS family. The count alone is
// ambiguous; paired with the mode it is not.
export function countMeaning(mode: RetentionMode, purgeable?: number, t: SystemT = englishSystemT): string {
  if (purgeable === undefined) return "";
  if (purgeable === 0) return t("system.retention.count.none");
  return familyEffect(mode) === "inert"
    ? t("system.retention.count.wouldMatch", { count: purgeable })
    : t("system.retention.count.willRemove", { count: purgeable });
}

// exportMisconfigured reports the one combination that silently does nothing: a family
// set to export-then-delete with no export directory configured. The sweeper refuses to
// run it, so the operator's data is neither exported nor pruned — and the report is the
// only place that is visible.
export function exportMisconfigured(mode: RetentionMode, exportDir: string | undefined): boolean {
  return familyEffect(mode) === "exports-then-deletes" && !exportDir;
}

// The purgeable keys that belong to a named family; every other key is a
// definition type ("agent", "skill", …) whose count is the definition-versions
// family's, split by type.
const FAMILY_COUNT_KEYS = new Set(["chats", "chats_internal", "mem", "mem_content", "empty_dossier"]);

export interface RetentionFamilyRow extends RetentionFamily {
  /** What the family removes, in a sentence. */
  about: string;
  /** Definition versions only: the purgeable count per definition type. */
  byType?: Record<string, number>;
  /** Definition versions only: how many newest versions are always kept. */
  keepLastN?: number;
  /** Internal chats only: deleted, never exported, whatever the shared chats mode says. */
  deleteOnly?: boolean;
}

// rowEffect is what a listed family does: its mode's effect, except that the
// internal-chat pass deletes without exporting even under export+prune (the
// sweeper's pruneSessionBatch export=false arm).
export function rowEffect(f: Pick<RetentionFamilyRow, "mode" | "deleteOnly">): FamilyEffect {
  const e = familyEffect(f.mode);
  return f.deleteOnly && e === "exports-then-deletes" ? "deletes" : e;
}

export interface RetentionReportFamilies {
  defs_mode: string;
  defs_max_age_ms: number;
  defs_keep_last_n: number;
  chats_mode: string;
  chats_max_age_ms: number;
  chats_internal_max_age_ms: number;
  mem_mode: string;
  mem_max_age_ms: number;
  mem_content_mode: string;
  mem_content_max_age_ms: number;
  empty_dossier_mode: string;
  empty_dossier_max_age_ms: number;
  purgeable?: Record<string, number>;
}

// retentionFamilies is the report's families in the order the page lists them,
// each with its preview count when the report carries counts (admins only).
export function retentionFamilies(rep: RetentionReportFamilies, t: SystemT = englishSystemT): RetentionFamilyRow[] {
  const p = rep.purgeable;
  let byType: Record<string, number> | undefined;
  let defsCount: number | undefined;
  if (p) {
    byType = {};
    defsCount = 0;
    for (const [k, v] of Object.entries(p)) {
      if (FAMILY_COUNT_KEYS.has(k)) continue;
      byType[k] = v;
      defsCount += v;
    }
  }
  return [
    {
      key: "defs",
      label: t("system.retention.family.defs.label"),
      mode: rep.defs_mode,
      maxAgeMs: rep.defs_max_age_ms,
      purgeable: defsCount,
      byType,
      keepLastN: rep.defs_keep_last_n,
      about: t("system.retention.family.defs.about"),
    },
    {
      key: "chats",
      label: t("system.retention.family.chats.label"),
      mode: rep.chats_mode,
      maxAgeMs: rep.chats_max_age_ms,
      purgeable: p?.chats,
      about: t("system.retention.family.chats.about"),
    },
    {
      key: "chats_internal",
      label: t("system.retention.family.chats_internal.label"),
      mode: rep.chats_mode,
      maxAgeMs: rep.chats_internal_max_age_ms,
      purgeable: p?.chats_internal,
      deleteOnly: true,
      about:
        t("system.retention.family.chats_internal.about"),
    },
    {
      key: "mem",
      label: t("system.retention.family.mem.label"),
      mode: rep.mem_mode,
      maxAgeMs: rep.mem_max_age_ms,
      purgeable: p?.mem,
      about: t("system.retention.family.mem.about"),
    },
    {
      key: "mem_content",
      label: t("system.retention.family.mem_content.label"),
      mode: rep.mem_content_mode,
      maxAgeMs: rep.mem_content_max_age_ms,
      purgeable: p?.mem_content,
      about: t("system.retention.family.mem_content.about"),
    },
    {
      key: "empty_dossier",
      label: t("system.retention.family.empty_dossier.label"),
      mode: rep.empty_dossier_mode,
      maxAgeMs: rep.empty_dossier_max_age_ms,
      purgeable: p?.empty_dossier,
      about: t("system.retention.family.empty_dossier.about"),
    },
  ];
}

// effectLabel is a family's effect as the list's short mark; an inert family
// shows its raw mode.
export function effectLabel(
  mode: RetentionMode,
  effect: FamilyEffect = familyEffect(mode),
  t: SystemT = englishSystemT,
): string {
  switch (effect) {
    case "deletes":
      return t("system.retention.effect.deletes");
    case "exports-then-deletes":
      return t("system.retention.effect.exports");
    default:
      return mode || "off";
  }
}

// ageText is a max age in whole days; 0 or less is no age.
export function ageText(ms: number, t: SystemT = englishSystemT): string {
  return ms > 0 ? t("system.retention.days", { days: Math.round(ms / 86_400_000) }) : "—";
}
