import type { Catalog } from "@loomcycle/i18n/catalog";
import { tree } from "./en/tree";
import { viewer } from "./en/viewer";
import { review } from "./en/review";
import { taxonomy } from "./en/taxonomy";

// The package's own English (RFC HQ), kept in one file per area of the UI so
// each stays readable. Each area prefixes its keys with its own names, and a
// test checks that no two areas define the same key.
//
// Namespace: "explorer", so a full key reads "explorer.tree.newFolder".
export const NAMESPACE = "explorer";

export const sections = { tree, viewer, review, taxonomy } as const;

export const en = { ...tree, ...viewer, ...review, ...taxonomy } as const satisfies Catalog;

export type EnKey = keyof typeof en;

/** Keys a translation may leave identical to the English: product names and
 *  identifiers that are not translated (see the glossary's "Keep in English"). */
export const SAME_AS_ENGLISH: readonly string[] = [];
