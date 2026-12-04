// The access and accounts area's translator (RFC HQ P8e). A component calls
// `const t = useAccessT();` then `t("access.users.title")`.
import { buildState, makeT, useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { access } from "./en/access";

export type AccessT = TFunction<typeof access>;

export function useAccessT(): AccessT {
  return useT(NAMESPACE, access);
}

/** A translator that always answers in English: the default of a lib helper
 *  that takes a `t`, so a caller outside React (and the helper's own unit
 *  tests) keeps the English it always had. */
export const englishAccessT: AccessT = makeT(buildState({}), NAMESPACE, access);
