// The system and compliance pages' translator (RFC HQ P8f): Health, Snapshots,
// Erasure, Audit, Maintenance, Runtime, Presets, Retention, Telemetry, Lanes and
// the section page frame. A component calls `const t = useSystemT();`.
//
// englishSystemT is the same translator bound to English, outside React: the
// lib helpers these pages use (lib/erasure, lib/lanes, lib/retention,
// lib/restoreSummary, the pages' model files) take a translator and default to
// it, so they keep returning the English their unit tests expect.
import { buildState, formattersFor, makeT, useT, type Formatters, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { system } from "./en/system";

export type SystemT = TFunction<typeof system>;

export function useSystemT(): SystemT {
  return useT(NAMESPACE, system);
}

export const englishSystemT: SystemT = makeT(buildState({}), NAMESPACE, system);

/** English formatters in the runtime's own time zone, for a lib helper called
 *  without the page's. */
export const englishFormat: Formatters = formattersFor("en");
