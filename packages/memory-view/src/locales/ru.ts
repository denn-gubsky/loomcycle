// @loomcycle/memory-view/locales/ru — the Russian bundle of the memory browser's text:
//   import memoryViewRu from "@loomcycle/memory-view/locales/ru";
//   <LoomcycleI18nProvider locale="ru" catalogs={[memoryViewRu]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { messages } from "../i18n/ru";

export default defineBundle(en, NAMESPACE, "ru", messages);
