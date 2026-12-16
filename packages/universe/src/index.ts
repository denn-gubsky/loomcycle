// Public API of @loomcycle/universe — the 3D star map of a loomcycle document
// scope (RFC FQ): documents as constellations of chunk stars, Path directories
// as formations. Keep this surface small and intentional.
//
// Styles ship separately: `import "@loomcycle/universe/styles.css"`.

export { default as UniverseNavigator, useUniverseDataLayer } from "./components/UniverseNavigator";
export type { UniverseNavigatorProps, UniverseDataSource } from "./components/UniverseNavigator";
export { default as UniverseView } from "./components/UniverseView";
export type { UniverseViewProps } from "./components/UniverseView";

export { dataLayerFromClient } from "./lib/dataLayer";
export { createLoomcycleClient } from "./lib/createClient";
export type { Connection } from "./lib/createClient";
export type { LinkReview, LinkWrite, StatementResult, UniverseDataLayer } from "./lib/dataLayer";
export { parseUniverseView, viewFields, UNIVERSE_LAYOUT_KIND } from "./lib/views";
export type { SavedUniverseView, UniverseViewState } from "./lib/views";
export type { CameraPose } from "./render/scene";
// The colour a group gets when the host names none (UniverseNavigator's
// colourBy), so a host's legend matches the map.
export { groupHex } from "./lib/groups";

export type {
  BrowseScope,
  DocScope,
  GraphSnapshot,
  GraphSnapshotInput,
  SearchHit,
  SnapshotInclude,
  SnapshotExternal,
  UniverseSelection,
} from "./types";

// Localization (RFC HQ). The bundles are subpath exports —
// `@loomcycle/universe/locales/uk`, `…/ru` — and both roots take `locale`,
// `catalogs` and `overrides`, or inherit them from a LoomcycleI18nProvider.
// The English and namespace are exported for a host that writes its own bundle.
export type { UniverseLocale } from "./components/UniverseNavigator";
export { en as universeEnglish, NAMESPACE as UNIVERSE_NAMESPACE } from "./i18n/en";
