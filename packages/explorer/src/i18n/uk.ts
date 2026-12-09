// The Ukrainian text of @loomcycle/explorer, one file per section as the English
// (./en.ts). Checked against the English by defineBundle (../locales/uk.ts)
// and by the catalog test. Terms follow the confirmed glossary,
// /loomcycle/docs/i18n-glossary in the loomcycle store.
import { tree } from "./uk/tree";
import { viewer } from "./uk/viewer";
import { review } from "./uk/review";
import { taxonomy } from "./uk/taxonomy";

export const messages = { ...tree, ...viewer, ...review, ...taxonomy };
