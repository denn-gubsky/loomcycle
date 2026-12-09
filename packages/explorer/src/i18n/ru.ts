// The Russian text of @loomcycle/explorer, one file per section as the English
// (./en.ts). Checked against the English by defineBundle (../locales/ru.ts)
// and by the catalog test. Terms follow the confirmed glossary,
// /loomcycle/docs/i18n-glossary in the loomcycle store.
import { tree } from "./ru/tree";
import { viewer } from "./ru/viewer";
import { review } from "./ru/review";
import { taxonomy } from "./ru/taxonomy";

export const messages = { ...tree, ...viewer, ...review, ...taxonomy };
