// The Russian text of the Web UI, one file per area as the English (./en.ts).
// Terms follow the confirmed glossary, /loomcycle/docs/i18n-glossary in the
// loomcycle store.
import { shell } from "./ru/shell";
import { nav } from "./ru/nav";
import { knowledge } from "./ru/knowledge";

export const messages = { ...shell, ...nav, ...knowledge };
