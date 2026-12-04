// The hidden `?lang=` switch (RFC HQ P6). The Web UI itself is English until
// its own catalogs land (P7–P9), and a page half in Ukrainian is worse than an
// English one, so there is no menu. A reviewer of the package catalogs opens
// any page with `?lang=uk` or `?lang=ru` to see the embedded packages (the
// Library, the explorer, the memory browser, the editors) in that language in
// context. The choice lasts for the browser tab, since the app's own links drop
// the query; `?lang=en` ends it.
import type { CatalogBundle } from "@loomcycle/i18n/catalog";

export type ReviewLocale = "uk" | "ru";

const KEY = "loomcycle.reviewLang";

function isReviewLocale(v: string | null): v is ReviewLocale {
  return v === "uk" || v === "ru";
}

/** The review locale asked for by the URL, else the one this tab already
 *  chose. `?lang=en` (or any other value) clears the choice. */
export function reviewLocale(
  search: string,
  store: Pick<Storage, "getItem" | "setItem" | "removeItem"> | null,
): ReviewLocale | null {
  const asked = new URLSearchParams(search).get("lang");
  if (asked !== null) {
    if (isReviewLocale(asked)) {
      store?.setItem(KEY, asked);
      return asked;
    }
    store?.removeItem(KEY);
    return null;
  }
  const kept = store?.getItem(KEY) ?? null;
  return isReviewLocale(kept) ? kept : null;
}

// One import per language, so neither language's bundles reach the main chunk
// and a reviewer of one never downloads the other.
function loadUk(): Promise<CatalogBundle[]> {
  return Promise.all([
    import("@loomcycle/library/locales/uk"),
    import("@loomcycle/def-fields/locales/uk"),
    import("@loomcycle/explorer/locales/uk"),
    import("@loomcycle/memory-view/locales/uk"),
    import("@loomcycle/universe/locales/uk"),
    import("@loomcycle/code-editor/locales/uk"),
  ]).then((mods) => mods.map((m) => m.default));
}

function loadRu(): Promise<CatalogBundle[]> {
  return Promise.all([
    import("@loomcycle/library/locales/ru"),
    import("@loomcycle/def-fields/locales/ru"),
    import("@loomcycle/explorer/locales/ru"),
    import("@loomcycle/memory-view/locales/ru"),
    import("@loomcycle/universe/locales/ru"),
    import("@loomcycle/code-editor/locales/ru"),
  ]).then((mods) => mods.map((m) => m.default));
}

/** The package bundles of a review locale. */
export function loadReviewBundles(
  locale: ReviewLocale,
): Promise<CatalogBundle[]> {
  return locale === "ru" ? loadRu() : loadUk();
}
