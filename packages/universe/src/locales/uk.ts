// @loomcycle/universe/locales/uk — the Ukrainian bundle of the document universe's text:
//   import universeUk from "@loomcycle/universe/locales/uk";
//   <LoomcycleI18nProvider locale="uk" catalogs={[universeUk]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { messages } from "../i18n/uk";

export default defineBundle(en, NAMESPACE, "uk", messages);
