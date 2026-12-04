// @loomcycle/explorer/locales/ru — the Russian bundle of the explorer's text:
//   import explorerRu from "@loomcycle/explorer/locales/ru";
//   <LoomcycleI18nProvider locale="ru" catalogs={[explorerRu]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { messages } from "../i18n/ru";

export default defineBundle(en, NAMESPACE, "ru", messages);
