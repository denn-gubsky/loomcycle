import type { Catalog } from "@loomcycle/i18n/catalog";

// The package's own English (RFC HQ). Keys are stable and component-first.
// Namespace: "universe", so a full key reads "universe.<key>".
export const NAMESPACE = "universe";

export const en = {
  // ---- the toolbar
  "toolbar.view": "View",
  "toolbar.structure": "structure",
  "toolbar.structureTitle": "Stars where the Path tree files them",
  "toolbar.meaning": "meaning",
  "toolbar.meaningTitle": "Stars where their content places them (the embedding projection)",
  // {route} is the runtime's projection route, shown as is.
  "toolbar.meaningOffTitle": "No projection yet: the runtime builds it with {route} or its projection sweeper",
  "toolbar.planar": "planar",
  "toolbar.planarTitle": "Drop the third component: a flat map of the first two",
  "toolbar.homeTitle": "Show the whole sky",
  "toolbar.frameTitle": "Frame the selection (or the search results)",
  "toolbar.link": "link",
  "toolbar.linkCancelTitle": "Cancel the new link (Esc)",
  "toolbar.linkTitle": "Link the selected star to another: pick the target next",
  "toolbar.linkDisabledTitle": "Select one star to link from",
  "toolbar.unselect": "unselect",
  "toolbar.unselectTitle": "Clear the selection and the checked search hits (Esc)",
  "toolbar.depth": "depth",
  "toolbar.depthTitle": "How many hops of links to draw around the selection",
  "toolbar.allTypes": "all types",
  "toolbar.typeTitle": "Only documents of this type",
  "toolbar.allStatuses": "all statuses",
  "toolbar.statusTitle": "Only documents in this status",
  "toolbar.focus": "focus",
  "toolbar.focusTitle": "Dim stars outside the selection's neighbourhood",
  "toolbar.animate": "animate",
  "toolbar.animateTitle": "Twinkle, rays and link flow (frozen when the system asks for reduced motion)",
  "toolbar.showDocument": "Show the document",
  "toolbar.maximize": "Maximize the map",
  // {lens} is the name of a lens of the tenant ontology, shown as is.
  "toolbar.lens": "lens: {lens}",
  "toolbar.lensTitle": "Each document sits where this lens of the ontology places it",
  "toolbar.lasso": "lasso",
  "toolbar.lassoTitle": "Draw around stars to pick their documents",
  "toolbar.lassoCancelTitle": "Cancel the lasso (Esc)",

  // ---- the status line: segments joined by " · "
  "status.failed": "load failed",
  "status.documents": { one: "{count} document", other: "{count} documents" },
  "status.chunks": { one: "{count} chunk", other: "{count} chunks" },
  "status.linksCapped": "links capped",
  "status.live": "live",
  "status.placed": { one: "{count} placed", other: "{count} placed" },
  "status.loading": { one: "loading… {count} document", other: "loading… {count} documents" },

  // ---- notices over the map
  "notice.noWebgl": "The star map needs WebGL, which this browser could not start ({error}). Use the tree view.",
  "notice.loadFailed": "Could not load the map: {error}",
  "notice.savedViewFailed": "saved view: {error}",
  "notice.empty": "No documents to show in this scope.",
  "notice.pickTarget": "Pick the star to link to (on the map or in the search results) · Esc cancels",
  "notice.lassoDraw": "Draw around the stars to pick · Esc cancels",
  // {detail} is the runtime's reason, e.g. "topics (no basis fitted yet)".
  "notice.lensUnavailable": "This lens has no map to show: {detail}",
  // {note} is the runtime's own words on why the map is empty.
  "notice.lensEmpty": "No map of the lens {lens} yet: {note}",
  "notice.lensNoMap": "No map of the lens {lens} yet.",

  // ---- the legend of link kinds ({kind} is a link kind, e.g. related)
  "legend.show": "Show {kind} links",
  "legend.hide": "Hide {kind} links",

  // ---- the hover tooltip
  "tooltip.formation": {
    one: "{count} document — click to fly in",
    other: "{count} documents — click to fly in",
  },
  "tooltip.chunks": { one: "{count} chunk", other: "{count} chunks" },

  // ---- text drawn in the scene
  "scene.query": "query",

  // ---- search
  "search.modeTitle": "Search by name, by content, or the scope's memory",
  "search.mode.names": "names",
  "search.mode.content": "content",
  "search.mode.memory": "memory",
  "search.placeholder.names": "Find a document or heading…",
  "search.placeholder.content": "Describe what you are looking for, Enter",
  "search.placeholder.memory": "Ask the scope's memory, Enter",
  "search.submit": "search",
  "search.frame": "frame",
  "search.frameTitle": "Frame the ticked results (or all of them)",
  "search.clear": "clear",
  "search.select": "Select {title}",

  // ---- the links panel
  "links.title": "Links",
  "links.notLoaded": "{id} (in a document not loaded)",
  "links.offMap": "Its document is not on the map",
  "links.goTo": "Go to this star",
  "links.status.proposed": "proposed",
  "links.status.asserted": "asserted",
  "links.status.rejected": "rejected",
  "links.status.expired": "expired",
  "links.accept": "Accept",
  "links.rejectTitle": "Reject (asks why)",
  "links.reasonPlaceholder": "Why is it wrong?",
  "links.reasonLabel": "Reason for rejecting",
  "links.reject": "reject",
  "links.cancel": "cancel",
  "links.more": { one: "{count} more not listed", other: "{count} more not listed" },

  // ---- the new-link dialog
  "dialog.title": "New link",
  "dialog.kind": "kind",
  "dialog.kindLabel": "Link kind",
  "dialog.proposeTitle": "Lands as proposed (dashed) and waits for a ruling",
  "dialog.propose": "propose for review",
  "dialog.assertTitle": "Sets the link at once",
  "dialog.assert": "assert now",
  "dialog.submitPropose": "propose",
  "dialog.submitLink": "link",
  "dialog.cancel": "cancel",

  // ---- saved views
  "views.button": "views",
  "views.buttonTitle": "Saved views of this map",
  "views.savePlaceholder": "Save this view as…",
  "views.saveLabel": "Title for the saved view",
  "views.save": "save",
  "views.loading": "Loading…",
  "views.empty": "No saved views in this scope.",
  "views.item.structure": "structure view",
  "views.item.meaning": "meaning view",
  "views.deleteTitle": "Delete this saved view",
  "views.deleteLabel": "Delete {title}",
} as const satisfies Catalog;

export type EnKey = keyof typeof en;

/** Keys a translation may leave identical to the English: product names and
 *  identifiers that are not translated (see the glossary's "Keep in English"). */
export const SAME_AS_ENGLISH: readonly string[] = [];
