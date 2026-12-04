// @loomcycle/universe/locales/ru — the Russian bundle of the document universe's text:
//   import universeRu from "@loomcycle/universe/locales/ru";
//   <LoomcycleI18nProvider locale="ru" catalogs={[universeRu]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { messages } from "../i18n/ru";

export default defineBundle(en, NAMESPACE, "ru", messages);
