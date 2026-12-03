import { useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE, en } from "./en";

/** The package's translator: `t("tabs.agents")`, `t("lineage.versions", { count })`. */
export function useLibT(): TFunction<typeof en> {
  return useT(NAMESPACE, en);
}
