// The Integrations area's translator (RFC HQ P9a): the page and its detail pane.
import { useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { integrations } from "./en/integrations";

export type IntegrationsT = TFunction<typeof integrations>;

export function useIntegrationsT(): IntegrationsT {
  return useT(NAMESPACE, integrations);
}
