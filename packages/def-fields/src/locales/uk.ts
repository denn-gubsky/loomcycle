// @loomcycle/def-fields/locales/uk — the Ukrainian bundle: the package chrome and
// both bundled registries (agentdef, hookdef). Pass it to the provider:
//   <LoomcycleI18nProvider locale="uk" catalogs={[defFieldsUk]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle, type CatalogBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { chrome, registry } from "../i18n/uk";

const chromeBundle = defineBundle(en, NAMESPACE, "uk", chrome);

const bundle: CatalogBundle = {
  ...chromeBundle,
  // The registry texts are keyed at runtime (<kind>.<path>.<text>); the catalog
  // test checks them against registryMessages() of each registry.
  messages: { ...chromeBundle.messages, ...registry },
};

export default bundle;
