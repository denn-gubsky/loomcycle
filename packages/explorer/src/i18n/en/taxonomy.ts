import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the taxonomy navigator (RFC HU): browsing the documents of the
// tenant ontology's concept schemes (TaxonomyNavigator.tsx and its switch in
// PathExplorer.tsx).
export const taxonomy = {
  // The navigator switch beside tree | stars.
  "taxonomy.nav": "taxonomy",
  "taxonomy.navTitle": "Browse documents by a taxonomy of the tenant ontology",
  "taxonomy.label": "Taxonomy",
  "taxonomy.tenantOnly": "Taxonomies belong to the tenant: switch to the tree to browse another scope",

  // The scheme picker and its line.
  "taxonomy.scheme": "Scheme",
  "taxonomy.showProposed": "show proposed",
  "taxonomy.showProposedTitle": "Also count and list placements that were proposed and not yet accepted",

  // States.
  "taxonomy.loading": "Loading…",
  "taxonomy.notConfirmed": "The tenant ontology is not confirmed, so there is no taxonomy to browse yet.",
  "taxonomy.noSchemes": "The tenant ontology declares no concept schemes.",
  "taxonomy.emptyScheme": "This scheme has no concepts yet.",
  "taxonomy.retry": "retry",
  "taxonomy.loadMore": "Load more ({count} shown)",
  "taxonomy.err.schemeNotFound": "This scheme is no longer in the ontology.",
  "taxonomy.err.nodeNotFound": "This concept is no longer in the scheme.",
  "taxonomy.err.forbidden": "You may not read this tenant's ontology.",
  "taxonomy.err.unavailable": "The ontology cannot be read right now.",
  "taxonomy.err.other": "Failed to load: {error}",

  // The concept tree.
  "taxonomy.unplaced": "(unplaced)",
  "taxonomy.unplacedTitle": "Documents this scheme places under no concept",
  "taxonomy.membersTitle": "Documents: {members} in all, {direct} placed here directly",
  "taxonomy.retired": "retired",
  "taxonomy.retiredTitle": "A retired concept: kept for reading, offered for no new placement",

  // The documents of the chosen concept.
  "taxonomy.documents": "Documents",
  "taxonomy.pickNode": "Pick a concept to list the documents placed on it.",
  "taxonomy.counts": "{direct} placed here · {members} in all",
  "taxonomy.noDocuments": "No document is placed directly on this concept.",
  "taxonomy.noUnplaced": "Every document is placed under a concept.",
  "taxonomy.proposed": "proposed",
  "taxonomy.proposedTitle": "Proposed by {method}, not yet accepted",
  "taxonomy.proposedConfidenceTitle": "Proposed by {method} with {confidence}% confidence, not yet accepted",
  "taxonomy.also": "also in",
} as const satisfies Catalog;
