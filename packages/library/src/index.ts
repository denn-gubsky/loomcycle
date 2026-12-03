// Public API of @loomcycle/library — the embeddable Agents / Skills / MCP-Servers
// substrate browser. Keep this surface small and intentional; it's the contract
// consumers depend on.
//
// Styles ship separately: `import "@loomcycle/library/styles.css"`.

export { default as Library, AgentsLibrary, SkillsLibrary, McpLibrary, HooksLibrary } from "./Library";
export type { LibraryProps, LibraryTab, LibraryActionCapabilities } from "./Library";

// Data types (the shapes the components render / the data layer produces).
export type {
  DefRow,
  DefListByNameResponse,
  LibraryEntry,
  LibraryListResponse,
  SubstrateKind,
  ServerCapabilities,
  Principal,
} from "./types";

// Connection → client factory (the default data-source path).
export { createLoomcycleClient } from "./lib/createClient";
export type { Connection } from "./lib/createClient";

// The data-layer seam: inject a custom implementation, or build one from a
// @loomcycle/client instance.
export { dataLayerFromClient, dataLayerFromConnection } from "./lib/dataLayer";
export type { LibraryDataLayer } from "./lib/dataLayer";

// The error-wording seam: a host that already words the runtime's refusals
// (access-control denials and the like) hands its formatter to <Library formatError>.
export type { ErrorFormatter } from "./lib/errorText";

// Localization (RFC HQ). The bundles are subpath exports —
// `@loomcycle/library/locales/uk`, `…/ru` — and the components take `locale`,
// `catalogs` and `overrides`, or inherit them from a LoomcycleI18nProvider.
// The English and namespace are exported for a host that writes its own bundle.
export { en as libraryEnglish, NAMESPACE as LIBRARY_NAMESPACE } from "./i18n/en";
