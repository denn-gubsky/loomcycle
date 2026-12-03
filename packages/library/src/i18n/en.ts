import type { Catalog } from "@loomcycle/i18n/catalog";
import { browse } from "./en/browse";
import { edit } from "./en/edit";
import { importer } from "./en/importer";

// The package's own English (RFC HQ), kept in one file per area of the UI so
// each stays readable. Each area prefixes its keys with its own names
// (browse: tabs., tree., lineage., def.; edit: edit., hookEdit.; importer:
// import.), and a test checks that no two areas define the same key.
//
// The fields of a definition's form are def-fields' own (its registries and
// chrome are translated by @loomcycle/def-fields/locales/<lang>, which a host
// loads beside this package's bundle).
//
// Namespace: "library", so a full key reads "library.tabs.agents".
export const NAMESPACE = "library";

export const sections = { browse, edit, importer } as const;

export const en = { ...browse, ...edit, ...importer } as const satisfies Catalog;

export type EnKey = keyof typeof en;

/** Keys a translation may leave identical to the English: product names and
 *  identifiers that are not translated (see the glossary's "Keep in English"). */
export const SAME_AS_ENGLISH: readonly string[] = [];
