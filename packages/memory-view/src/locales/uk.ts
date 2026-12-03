// @loomcycle/memory-view/locales/uk — the Ukrainian bundle of the memory browser's text:
//   import memoryViewUk from "@loomcycle/memory-view/locales/uk";
//   <LoomcycleI18nProvider locale="uk" catalogs={[memoryViewUk]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { messages } from "../i18n/uk";

export default defineBundle(en, NAMESPACE, "uk", messages);
