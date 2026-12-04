import type { Catalog } from "@loomcycle/i18n/catalog";

// The package's own English (RFC HQ). Keys are stable and component-first.
// Namespace: "loomboard", so a full key reads "loomboard.<key>".
export const NAMESPACE = "loomboard";

export const en = {
  // LoomboardRoot: shown when no data source was passed.
  "root.noSource": "@loomcycle/loomboard: provide a {connection}, {client}, or {dataLayer} prop.",

  // LoomboardBody: the toolbar and the empty main pane.
  "body.scope": "Scope",
  "body.scopeUser": "user",
  "body.scopeTenant": "tenant",
  "body.edit": "Edit",
  "body.delete": "Delete",
  "body.placeholder": "Select a view, or create one with {new}.",

  // SavedViewList: the left rail.
  "list.title": "Views",
  "list.new": "+ New",
  "list.newTitle": "New view",
  "list.loading": "Loading…",
  "list.empty": "No saved views yet.",
  "list.untitled": "(untitled view)",

  // BoardView: the head of a board, its states, and the star-map handoff.
  "board.loading": "Loading…",
  "board.kind.table": "table",
  "board.kind.cards": "cards",
  "board.kind.kanban": "kanban",
  "board.kind.list": "list",
  "board.kind.universe": "star map",
  "board.openStarMap": "Open in the star map",
  "board.starMapHint": "A star-map view: open it from the star map's views menu in the document explorer.",

  // layouts: the rows of a board.
  "layout.empty": "No rows match this view.",
  "layout.colTitle": "Title",
  "layout.colType": "Type",
  "layout.colStatus": "Status",
  "layout.colUpdated": "Updated",

  // ViewEditor: the query builder and layout picker.
  "editor.editHead": "Edit view",
  "editor.newHead": "New view",
  "editor.needsTitle": "A view needs a title.",
  "editor.title": "Title",
  "editor.titlePlaceholder": "e.g. RFCs by status",
  "editor.source": "Source",
  "editor.sourceDocuments": "Documents",
  "editor.sourceChunks": "Chunks",
  "editor.layout": "Layout",
  "editor.layoutTable": "Table",
  "editor.layoutCards": "Cards",
  "editor.layoutKanban": "Kanban",
  "editor.layoutList": "List",
  "editor.type": "Type",
  "editor.typePlaceholder": "e.g. rfc",
  "editor.status": "Status",
  "editor.statusPlaceholder": "e.g. draft",
  "editor.tag": "Tag",
  "editor.tagPlaceholder": "e.g. area/ui",
  "editor.underPath": "Under path",
  "editor.documentId": "Document id (chunks source)",
  "editor.groupBy": "Group by",
  "editor.groupStatus": "Status",
  "editor.groupType": "Type",
  "editor.sortBy": "Sort by",
  "editor.sortUpdated": "Updated",
  "editor.sortTitle": "Title",
  "editor.sortPosition": "Position",
  "editor.cancel": "Cancel",
  "editor.saving": "Saving…",
  "editor.save": "Save",
  "editor.create": "Create",
} as const satisfies Catalog;

export type EnKey = keyof typeof en;

/** Keys a translation may leave identical to the English: product names and
 *  identifiers that are not translated (see the glossary's "Keep in English"). */
export const SAME_AS_ENGLISH: readonly string[] = [];
