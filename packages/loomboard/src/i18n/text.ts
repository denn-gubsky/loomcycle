import { useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE, en } from "./en";

/** The package's translator: `t("list.title")`, `t("editor.title")`. */
export function useLbT(): TFunction<typeof en> {
  return useT(NAMESPACE, en);
}
