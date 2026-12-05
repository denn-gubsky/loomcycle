// The knowledge area's translator (RFC HQ P8c): `const t = useKnowledgeT();`
// then `t("knowledge.volumes.title")`. Kept out of index.ts so the areas
// translated in parallel never touch the same file.
import { useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { knowledge } from "./en/knowledge";

export type KnowledgeT = TFunction<typeof knowledge>;

export function useKnowledgeT(): KnowledgeT {
  return useT(NAMESPACE, knowledge);
}
