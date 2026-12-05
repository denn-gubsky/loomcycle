// The Integrations area's translators (RFC HQ P9a): the page and its detail pane
// (useIntegrationsT) and the edit modal (useIntegrationEditT).
//
// englishIntegrationEditT is the modal's translator bound to English, outside
// React: the form's exported validate* helpers take a translator and default to
// it, so their unit tests keep reading the English they assert.
import { buildState, makeT, useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { integrations } from "./en/integrations";
import { integrationEdit } from "./en/integrationEdit";

export type IntegrationsT = TFunction<typeof integrations>;
export type IntegrationEditT = TFunction<typeof integrationEdit>;

export function useIntegrationsT(): IntegrationsT {
  return useT(NAMESPACE, integrations);
}

export function useIntegrationEditT(): IntegrationEditT {
  return useT(NAMESPACE, integrationEdit);
}

export const englishIntegrationEditT: IntegrationEditT = makeT(buildState({}), NAMESPACE, integrationEdit);
