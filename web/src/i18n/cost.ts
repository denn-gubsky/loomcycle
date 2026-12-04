// The cost & models area's translator (RFC HQ P8d), kept in the area's own file
// so the areas translated in parallel do not meet in index.ts. A component calls
// `const t = useCostT();` and, for figures, `const nw = useCostNumbers();` (the
// locale's formatters with the unit words the Usage pages put beside them).
import { useMemo } from "react";
import { useFormat, useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { cost } from "./en/cost";
import type { DimWords, NumberWords } from "../lib/usageReport";
import type { LimitWords } from "../pages/limits/model";

export type CostT = TFunction<typeof cost>;

export function useCostT(): CostT {
  return useT(NAMESPACE, cost);
}

export function useCostNumbers(): NumberWords {
  const f = useFormat();
  const t = useCostT();
  return useMemo(
    () => ({
      f,
      seconds: (value: string) => t("cost.unit.seconds", { value }),
      millis: (value: string) => t("cost.unit.millis", { value }),
      minutes: (value: string) => t("cost.unit.minutes", { value }),
    }),
    [f, t],
  );
}

export function dimWords(t: CostT): DimWords {
  return {
    unknownParen: t("cost.usage.empty.unknownParen"),
    unknown: t("cost.usage.empty.unknown"),
    none: t("cost.usage.empty.none"),
    defaultTenant: t("cost.usage.empty.defaultTenant"),
    noUser: t("cost.usage.empty.noUser"),
    other: t("cost.usage.empty.other"),
  };
}

export function limitWords(t: CostT): LimitWords {
  return { everyTenant: t("cost.limits.everyTenant"), noSubject: t("cost.limits.noSubject"), shared: t("cost.limits.shared") };
}
