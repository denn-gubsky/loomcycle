// @loomcycle/library/locales/uk — the Ukrainian bundle of the Library's own
// text. The definition forms are @loomcycle/def-fields, whose bundle a host
// loads beside this one:
//   import libraryUk from "@loomcycle/library/locales/uk";
//   import defFieldsUk from "@loomcycle/def-fields/locales/uk";
//   <LoomcycleI18nProvider locale="uk" catalogs={[libraryUk, defFieldsUk]}>
// React-free (imports only @loomcycle/i18n/catalog), so a server component may
// import it.
import { defineBundle } from "@loomcycle/i18n/catalog";
import { NAMESPACE, en } from "../i18n/en";
import { messages } from "../i18n/uk";

export default defineBundle(en, NAMESPACE, "uk", messages);
