// The Russian text of @loomcycle/library, one file per section as the English
// (./en.ts). Checked against the English by defineBundle (../locales/ru.ts)
// and by the catalog test. Terms follow the confirmed glossary,
// /loomcycle/docs/i18n-glossary in the loomcycle store.
import { browse } from "./ru/browse";
import { edit } from "./ru/edit";
import { importer } from "./ru/importer";

export const messages = { ...browse, ...edit, ...importer };
