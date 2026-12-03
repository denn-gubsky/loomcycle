import type { Catalog } from "@loomcycle/i18n/catalog";

// The package's own English (RFC HQ). Keys are stable and component-first.
// Namespace: "memory-view", so a full key reads "memory-view.<key>".
export const NAMESPACE = "memory-view";

export const en = {
} as const satisfies Catalog;

export type EnKey = keyof typeof en;

/** Keys a translation may leave identical to the English: product names and
 *  identifiers that are not translated (see the glossary's "Keep in English"). */
export const SAME_AS_ENGLISH: readonly string[] = [];
