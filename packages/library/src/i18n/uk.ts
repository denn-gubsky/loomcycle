// The Ukrainian text of @loomcycle/library, one file per section as the English
// (./en.ts). Checked against the English by defineBundle (../locales/uk.ts)
// and by the catalog test. Terms follow the confirmed glossary,
// /loomcycle/docs/i18n-glossary in the loomcycle store.
import { browse } from "./uk/browse";
import { edit } from "./uk/edit";
import { importer } from "./uk/importer";

export const messages = { ...browse, ...edit, ...importer };
