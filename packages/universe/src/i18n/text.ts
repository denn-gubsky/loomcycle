import { buildState, makeT, useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE, en } from "./en";

export type UniverseT = TFunction<typeof en>;

/** The package's translator: `t("toolbar.structure")`, `t("status.documents", { count })`. */
export function useUniverseT(): UniverseT {
  return useT(NAMESPACE, en);
}

/** The English translator, for helpers called outside a component (and their
 *  tests), so they keep their English output when no t is passed. */
export const englishT: UniverseT = makeT(buildState({}), NAMESPACE, en);
