// The access and accounts area's translator (RFC HQ P8e). A component calls
// `const t = useAccessT();` then `t("access.users.title")`.
import { useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { access } from "./en/access";

export type AccessT = TFunction<typeof access>;

export function useAccessT(): AccessT {
  return useT(NAMESPACE, access);
}
