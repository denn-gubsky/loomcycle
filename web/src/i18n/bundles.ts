// The catalogs a language needs: the Web UI's own and those of the embedded
// packages (the Library, the explorer, the memory browser, the editors). One
// import list per language, so neither language reaches the main chunk and a
// reader of one never downloads the other.
import type { CatalogBundle } from "@loomcycle/i18n/catalog";
import type { Language } from "./language";

function loadUk(): Promise<CatalogBundle[]> {
  return Promise.all([
    import("./locales/uk"),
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
    import("./locales/ru"),
    import("@loomcycle/library/locales/ru"),
    import("@loomcycle/def-fields/locales/ru"),
    import("@loomcycle/explorer/locales/ru"),
    import("@loomcycle/memory-view/locales/ru"),
    import("@loomcycle/universe/locales/ru"),
    import("@loomcycle/code-editor/locales/ru"),
  ]).then((mods) => mods.map((m) => m.default));
}

/** The bundles of a language; English is built into every package. */
export function loadBundles(lang: Language): Promise<CatalogBundle[]> {
  if (lang === "uk") return loadUk();
  if (lang === "ru") return loadRu();
  return Promise.resolve([]);
}
