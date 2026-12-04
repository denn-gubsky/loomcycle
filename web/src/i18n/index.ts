// The Web UI's translator (RFC HQ step 2). A component calls `const t = useWebT();`
// and then `t("shell.signInAgain")`; plurals `t("shell.count.runs", { count })`;
// inline markup `t.rich(...)`. The nav's keys are derived from the menu tables
// and looked up with `t.dynamic(navItemKey(item), item.label)`.
import { useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { shell } from "./en/shell";

export type WebT = TFunction<typeof shell>;

export function useWebT(): WebT {
  return useT(NAMESPACE, shell);
}
