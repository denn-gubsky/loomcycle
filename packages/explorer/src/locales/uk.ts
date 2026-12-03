// @loomcycle/explorer/locales/uk — the Ukrainian bundle of the explorer's text:
//   import explorerUk from "@loomcycle/explorer/locales/uk";
//   <LoomcycleI18nProvider locale="uk" catalogs={[explorerUk]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { messages } from "../i18n/uk";

export default defineBundle(en, NAMESPACE, "uk", messages);
