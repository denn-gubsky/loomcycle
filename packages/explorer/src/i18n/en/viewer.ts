import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the document viewer: the chunk tree, the reading view, the chunk editor, history and diff, annotations, the colour scheme and images (DocumentViewer.tsx, DocumentViewerBody.tsx, DocumentChunkTree.tsx, ChunkEditorModal.tsx, HistoryModal.tsx, AnnotationCard.tsx, AnnotationPanel.tsx, ColorSchemeEditor.tsx, Markdown.tsx, Mermaid.tsx, DocUnavailable.tsx and their lib helpers).
export const viewer = {
  // ---- Shared by the viewer's surfaces
  "viewer.untitled": "(untitled)",
  "viewer.loading": "Loading…",
  "viewer.cancel": "cancel",
  "viewer.save": "save",
  "viewer.saving": "saving…",
  "viewer.close": "close",
  "viewer.delete": "delete",

  // ---- The document header
  "viewer.edit": "edit",
  "viewer.editTitle": "Edit the document's title, type, status and opening text",
  "viewer.documentActions": "Document actions",
  // The note shown for a moment after a copy.
  "viewer.copied.chunkId": "chunk id copied",
  "viewer.copied.documentId": "document id copied",
  "viewer.copied.link": "link copied",
  "viewer.copyFailed.chunkId": "could not copy the chunk id",
  "viewer.copyFailed.documentId": "could not copy the document id",
  "viewer.copyFailed.link": "could not copy the link",

  // ---- The side panels and their rail
  "viewer.panel.annotation": "annotation",
  "viewer.panel.references": "references",
  "viewer.panel.classification": "classification",
  "viewer.panel.history": "history",
  // {panel} is one of viewer.panel.*.
  "viewer.panelLabel": "{panel} panel",
  "viewer.panels": "Panels",
  // A rail button's label: {panel} is viewer.panel.*, {what} one of viewer.rail.*.
  "viewer.rail.label": "{panel}, {what}",
  "viewer.rail.references": { one: "{count} on this chunk", other: "{count} on this chunk" },
  "viewer.rail.waiting": { one: "{count} waiting for review", other: "{count} waiting for review" },
  "viewer.rail.nothingWaiting": "nothing waiting",
  "viewer.rail.outOfDate": "out of date",
  "viewer.docHeading": "Document",
  "viewer.noLinks": "This document has no links.",
  "viewer.nothingWaiting": "Nothing is waiting for review.",
  "viewer.classifyDocument": "classify this document",
  "viewer.historyHint": "Select a chunk to see its history.",

  // ---- The chunk outline
  "outline.heading": "Outline",
  // The pane's name in "Collapse the …" / "Show the …" (pane.* in the tree area).
  "outline.paneLabel": "chunk outline",
  // What the folded outline's count counts.
  "outline.countLabel": { one: "chunk", other: "chunks" },
  "outline.treeLabel": "Chunk outline",
  "outline.empty": "No chunks.",
  "outline.linked": "linked",

  // ---- A chunk on the page
  "chunk.actions": "{title} — chunk actions",
  "chunk.revisionTitle": "Revision",
  // {revision} is the revision number, written as is.
  "chunk.revision": "rev {revision}",
  "chunk.viewSource": "view source",
  "chunk.viewSourceTitle": "Show this chunk's Markdown source",
  "chunk.history": "history",
  "chunk.historyTitle": "This chunk's edit history and diffs",
  "chunk.copyId": "copy id",
  "chunk.copyIdTitle": "Copy this chunk's id",
  "chunk.edit": "edit",
  "chunk.readFailed": "This chunk could not be read: {error}",
  "chunk.emptyDiagram": "(empty diagram)",
  // The titles new chunks are created with.
  "chunk.newText": "Text",
  "chunk.newDiagram": "Diagram",
  "chunk.deleteHeading": "Delete chunk",
  "chunk.deleteConfirm": "Delete “{title}” and all of its sub-chunks? This cannot be undone.",

  // ---- The "more" menu
  "more.label": "More actions",
  "more.addText": "add text",
  "more.addTextTitle": "Add a text chunk after “{title}”, at the same level",
  "more.addChild": "add child",
  "more.addChildTitle": "Add a chunk nested under “{title}” (in the ontology, a child is a subclass)",
  "more.addChildDisabled": "Select a chunk first — this nests a new chunk under it",
  "more.addImage": "add image",
  "more.addImageTitle": "Add an image chunk (upload — or paste a screenshot into the view)",
  "more.addDiagram": "add diagram",
  "more.addDiagramTitle": "Add a Mermaid diagram chunk",
  "more.chunkUp": "move chunk up",
  "more.chunkUpTitle": "Move “{title}” up within its level",
  "more.chunkDown": "move chunk down",
  "more.chunkDownTitle": "Move “{title}” down within its level",
  "more.chunkDelete": "delete chunk…",
  "more.chunkDeleteTitle": "Delete “{title}” and its sub-chunks",
  "more.colors": "colours",
  "more.colorsOn": "colours (on)",
  "more.colorsTitle": "Colours — tint chunk rows and the Path tree by type/status",
  "more.classify": "classify",
  "more.classifyTitle":
    "Classify — what this document is, by the confirmed ontology (a report first; nothing is written until Apply)",
  "more.changeType": "change subject type",
  "more.changeTypeTitle": "Change this subject's type to another type in force",
  "more.assistant": "assistant",
  "more.closeAssistant": "close assistant",
  "more.assistantTitle": "Document Assistant — instruct an agent to restructure/import/link chunks",
  "more.rename": "rename / move",
  "more.transfer": "copy / move to…",
  "more.transferTitle": "Copy or move to another scope",
  "more.copyId": "copy document id",
  "more.copyIdTitle": "Copy this document's id, for a workflow over the MCP/HTTP API",
  "more.copyLink": "copy link",
  "more.copyLinkTitle": "Copy a loom:doc link to this document, the form agents cite it by",
  "more.reload": "reload",
  "more.reloadTitle": "Read the document again",
  "more.deleteDocument": "delete document…",

  // ---- Downloads of the whole document
  // {format} is one of download.format.*.
  "download.item": "download {format}",
  "download.preparing": "Preparing {format}",
  "download.format.pdf": "PDF",
  "download.format.docx": "Word (.docx)",
  "download.format.odt": "OpenDocument (.odt)",
  "download.format.epub": "E-book (.epub)",
  "download.format.html": "HTML",
  "download.format.md": "Markdown (.md)",
  "download.format.canvas": "Canvas (.canvas)",
  "download.title.pdf": "Render the whole document as a PDF file",
  "download.title.docx": "Render the whole document as a Word document",
  "download.title.odt": "Render the whole document as an OpenDocument text file",
  "download.title.epub": "Render the whole document as an EPUB e-book",
  "download.title.html": "Render the whole document as a web page",
  "download.title.md": "Download the whole document as Markdown, with the metadata comments that let it be imported back",
  "download.title.canvas": "Download the whole document as a node/edge canvas graph (.canvas)",

  // ---- Images
  "image.alt": "image",
  "image.failed": "Image failed to load: {error}",
  "image.loading": "Loading image…",
  "image.unsupported": "unsupported image type \"{type}\" (png, jpeg, gif, webp only)",
  "image.unknownType": "unknown",

  // ---- Mermaid diagrams
  "mermaid.failed": "diagram failed to render",
  "mermaid.rendering": "rendering diagram…",

  // ---- A document that cannot be opened
  "unavailable.lead": "This document can’t be opened.",
  // {scope} is the scope, shown as code.
  "unavailable.reasons": "It may have been deleted, live in a scope other than {scope}, or not be yours to read.",

  // ---- The chunk editor
  "editor.heading": "Edit chunk",
  // {error} is the runtime's refusal.
  "editor.conflict": "{error} — reopen the chunk to load the latest, then reapply your edit.",
  "editor.fieldsInvalid": "fields must be valid JSON: {error}",
  "editor.title": "Title",
  "editor.type": "Type",
  "editor.status": "Status",
  "editor.tags": "Tags",
  "editor.none": "(none)",
  "editor.tagsPlaceholder": "area/sub, priority/high",
  "editor.tagsHint": "Comma-separated; nest with a slash: area/sub, priority/high",
  "editor.replaceImage": "Replace image",
  "editor.bodyMermaid": "Mermaid source",
  "editor.bodyCaption": "Caption (optional)",
  "editor.bodyMarkdown": "Body (Markdown)",
  "editor.preview": "Preview",
  "editor.enterMermaid": "(enter Mermaid source)",
  "editor.fields": "Fields (JSON, optional)",
  "editor.fieldsLabel": "Fields (JSON)",

  // ---- History and diff
  "history.heading": "History",
  "history.headingFor": "History — {title}",
  "history.loading": "loading…",
  "history.empty": "No history recorded for this chunk.",
  "history.unknownActor": "unknown",
  "history.compare": "Compare",
  "history.from": "diff from revision",
  "history.to": "diff to revision",
  "history.diff": "diff",
  "history.emptyBody": "(empty)",
  "history.hint": "Select a revision to view it, or compare two.",
  "history.noDifferences": "(no differences)",

  // ---- Annotations
  "annotation.title": "Annotation",
  "annotation.briefTitle": "Annotation brief",
  "annotation.stale": "stale",
  "annotation.staleTitle": "The text has changed since this annotation was written",
  "annotation.none": "none",
  "annotation.manual": "manual",
  "annotation.manualTitle": "Written or edited by a person",
  "annotation.level.branch": "branch",
  "annotation.level.document": "document",
  "annotation.level.path": "path",
  "annotation.level.scheme": "scheme",
  "annotation.level.concept": "concept",
  "annotation.level.class": "class",
  "annotation.meta.level": "level",
  "annotation.meta.language": "language",
  "annotation.meta.model": "model",
  "annotation.meta.written": "written",
  "annotation.meta.by": "by",
  "annotation.meta.source": "source",
  "annotation.meta.state": "state",
  "annotation.byHand": "written by hand",
  "annotation.staleState": "stale: the text changed after this was written",
  // The writer of a record a run wrote; {run} is the run id.
  "annotation.writtenByRun": "run {run}",
  "annotation.edit": "edit",
  "annotation.regenerate": "regenerate",
  "annotation.regenerating": "regenerating…",
  "annotation.regenerateTitle": "Ask for it to be written again from the current text",
  "annotation.empty": "No annotation has been written for this yet.",
  "annotation.write": "write",
  "annotation.generate": "generate",
  "annotation.generating": "generating…",
  // {level} is one of annotation.level.*; {count} and {max} are written as is.
  "annotation.briefLabel": "Brief ({level}) · {count}/{max}",
  "annotation.abstractLabel": "Abstract · {count}/{max}",
  "annotation.briefPlaceholder": "One sentence",
  "annotation.abstractPlaceholder": "One paragraph",
  "annotation.hint": "Saved as written by hand: the background walk will not replace it.",
  "annotation.briefRequired": "The brief is required.",
  "annotation.briefTooLong": "The brief is longer than {max} characters.",
  "annotation.abstractRequired": "The abstract is required.",
  "annotation.abstractTooLong": "The abstract is longer than {max} characters.",

  // ---- The annotation card
  "card.outOfDate": "annotation out of date",

  // ---- The colour scheme editor
  "color.heading": "Document colors",
  "color.noType": "this document has no type to match",
  "color.applied": {
    one: "Applied to {count} other {type} document.",
    other: "Applied to {count} other {type} documents.",
  },
  "color.enable": "Enable coloring for this document",
  "color.hint":
    "Document rows are tinted by type + status; chunk tiles by status. Colors apply as a semi-transparent wash so text stays readable.",
  "color.docGroup": "Document (type · status)",
  "color.chunkGroup": "Chunks (status)",
  "color.copyTitle": "Apply this palette to every other {type} document",
  "color.noTypeTitle": "This document has no type",
  "color.copyToType": "copy to all {type} documents",
  "color.copyToSameType": "copy to all same-type documents",
} as const satisfies Catalog;
