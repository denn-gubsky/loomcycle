// A restore's `restored` map carries every counter by name, including the ones
// that count rows the restore HELD BACK: a refused definition or active pointer
// (`*_refused`), a workspace, team channel row or SQL Memory scope left out
// (`*_skipped`), a SQL Memory scope an error stopped (`*_failed`), or a trigger written disabled because the snapshot stripped
// its literal credentials. Shown under "restored" those read as successes, so
// they get their own line. The CLI (`loomcycle restore`) splits the map the
// same way.
import { englishSystemT, type SystemT } from "../i18n/system";

export interface RestoreSummary {
  // The counts of rows written, as one line.
  restored: string;
  // The held-back counts above zero, as one line; absent when there are none.
  notRestored?: string;
}

export function isHeldBack(key: string): boolean {
  return key.endsWith("_refused") || key.endsWith("_skipped") || key.endsWith("_failed") || key === "defs_disabled_for_credentials";
}

export function summarizeRestore(counts: Record<string, number>, t: SystemT = englishSystemT): RestoreSummary {
  const written: string[] = [];
  const held: string[] = [];
  for (const k of Object.keys(counts).sort()) {
    const n = counts[k];
    // code_defs counts what the instance holds now, not what was restored; a
    // warning names the definitions to check.
    if (!n || n <= 0 || k === "code_defs") continue;
    (isHeldBack(k) ? held : written).push(`${k}=${n}`);
  }
  let restored: string;
  if (written.length > 0) {
    restored = t("system.snapshots.restore.restored", { counts: written.join(", ") });
  } else if (held.length > 0) {
    restored = t("system.snapshots.restore.noNewRows");
  } else {
    restored = t("system.snapshots.restore.nothingNew");
  }
  return held.length > 0
    ? { restored, notRestored: t("system.snapshots.restore.notRestored", { counts: held.join(", ") }) }
    : { restored };
}
