import type { PresetUnit } from "../../api";
import { englishSystemT, type SystemT } from "../../i18n/system";

// The Presets page's grouping and wording, kept out of the view so they are
// tested on their own.

// ENV_UNIT is the env template's key in the tree: no embedded unit can be named
// so, since unit names are file names.
export const ENV_UNIT = "__env__";
export const ENV_NAME = ".env.insecure.example";

export interface UnitGroup {
  key: string;
  label: string;
  units: PresetUnit[];
}

const GROUP_LABEL = {
  preset: "system.presets.group.preset",
  bundle: "system.presets.group.bundle",
} as const;

// groupUnits groups the embedded units by kind, presets first, then bundles, then
// any kind a newer server adds (by name), then the env template.
export function groupUnits(units: PresetUnit[], t: SystemT = englishSystemT): UnitGroup[] {
  const byKind = new Map<string, PresetUnit[]>();
  for (const u of units) {
    const list = byKind.get(u.kind) ?? [];
    list.push(u);
    byKind.set(u.kind, list);
  }
  const rank = (k: string) => (k === "preset" ? 0 : k === "bundle" ? 1 : 2);
  const groups: UnitGroup[] = [...byKind.entries()]
    .sort(([a], [b]) => rank(a) - rank(b) || a.localeCompare(b))
    .map(([kind, list]) => ({
      key: kind,
      label: kind === "preset" || kind === "bundle" ? t(GROUP_LABEL[kind]) : `${kind}s`,
      units: [...list].sort((a, b) => a.name.localeCompare(b.name)),
    }));
  groups.push({
    key: "env",
    label: t("system.presets.envTemplate"),
    units: [{ name: ENV_UNIT, kind: "env", description: t("system.presets.envDescription") }],
  });
  return groups;
}

export function unitLabel(name: string): string {
  return name === ENV_UNIT ? ENV_NAME : name;
}

// selectHint is the line that puts the unit in the config stack: the
// `presets:` list of loomcycle.yaml, or LOOMCYCLE_PRESETS (which takes
// precedence). A bundle adds agents, so it is shown after base, which supplies
// the providers and tiers; the env template is copied, not selected.
export function selectHint(u: PresetUnit): string | null {
  if (u.kind === "env") return null;
  const stack = u.kind === "bundle" ? `base, ${u.name}` : u.name;
  return `presets: [${stack}]`;
}

export function lineCount(text: string): number {
  if (text === "") return 0;
  return text.split("\n").length - (text.endsWith("\n") ? 1 : 0);
}
