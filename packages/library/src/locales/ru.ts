// @loomcycle/library/locales/ru — the Russian bundle of the Library's own
// text. The definition forms are @loomcycle/def-fields, whose bundle a host
// loads beside this one:
//   import libraryRu from "@loomcycle/library/locales/ru";
//   import defFieldsRu from "@loomcycle/def-fields/locales/ru";
//   <LoomcycleI18nProvider locale="ru" catalogs={[libraryRu, defFieldsRu]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { messages } from "../i18n/ru";

export default defineBundle(en, NAMESPACE, "ru", messages);
