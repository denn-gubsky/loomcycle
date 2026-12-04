import { useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE, en } from "./en";

/** The package's translator: `t("tree.newFolder")`, `t("tree.documents", { count })`. */
export function useExT(): TFunction<typeof en> {
  return useT(NAMESPACE, en);
}
