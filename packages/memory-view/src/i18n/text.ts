import { buildState, makeT, useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE, en, type EnKey } from "./en";

/** The package's translator: `t("tabs.entries")`, `t("count.keys", { count })`. */
export function useMvT(): TFunction<typeof en> {
  return useT(NAMESPACE, en);
}

/** A translator a non-React helper takes, so it can be handed useMvT()'s t or
 *  fall back to the built-in English and keep its exact output for callers that
 *  pass none. */
export type MvT = (key: EnKey, vars?: Readonly<Record<string, string | number>>) => string;

/** The English the helpers default to. */
export const englishT: MvT = makeT(buildState({}), NAMESPACE, en);
