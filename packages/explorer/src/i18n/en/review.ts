import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the knowledge-base panels: connections, cross-references, statements and their review, classification and subject types (Connections.tsx, CrossReferences.tsx, ProposalReview.tsx, Statement.tsx, Classification.tsx, SubjectTypeModal.tsx, ChunkTarget.tsx and their lib helpers).
export const review = {
  // ---- the Connections panel (Connections.tsx) ----
  // The toggle; its ▶ / ▼ mark is outside the message.
  "connections.title": "Connections",
  "connections.selectChunk": "Select a chunk.",
  "connections.loading": "loading…",
  "connections.none": "none",
  "connections.backlinks": "Backlinks",
  "connections.auto": "auto",
  "connections.autoTitle": "Auto-linked from a [[wikilink]]",
  "connections.related": "Related",
  // The related op refused because the deployment has no embedder.
  "connections.relatedNotConfigured": "semantic search not configured",
  "connections.scoreTitle": "similarity score",
  "connections.mentions": "Unlinked mentions",
  // The unlinked-mention list was cut short by the runtime.
  "connections.more": "(more…)",

  // ---- the References list and the relationship graph (CrossReferences.tsx) ----
  "refs.incomplete":
    "Showing the first {count} links of this document; it has more, which are not shown here or in the graph.",
  "refs.heading": "References",
  "refs.empty": "This chunk has no links.",
  // The graph's toggle; its ▶ / ▼ mark is outside the message.
  "refs.graph": "relationship graph ({count})",
  "refs.showTop": "show top {count}",
  "refs.showAll": "show all {count}",

  // ---- relation kinds the runtime itself writes. A kind an ontology declares
  // shows as it is written: it is the tenant's own name. ----
  "edges.kind.references": "references",
  "edges.kind.mentions": "mentions",
  // The graph's label for an edge that carries no kind.
  "edges.kind.link": "link",

  // ---- a statement's envelope on a row (Statement.tsx, lib/statement.ts) ----
  // The status badge of a statement that does not simply hold.
  "statement.status.proposed": "proposed",
  "statement.status.rejected": "rejected",
  "statement.status.asserted": "asserted",
  "statement.status.expired": "expired",
  // How an unusual statement was made (its `method`); an unknown one shows as it is.
  "statement.method.import": "import",
  "statement.method.sync": "sync",
  "statement.method.canvas": "canvas",
  "statement.method.runtime": "runtime",
  "statement.method.consolidator": "consolidator",
  "statement.method.agent": "agent",
  "statement.method.classify": "classify",
  "statement.method.ontology": "ontology",
  "statement.methodTitle": "how this relation was made",
  // The badge on a statement an operator or a judge model ruled on; its tooltip
  // is statement.verdict*. {judge} is who judged, {date} a UTC date (YYYY-MM-DD).
  "statement.judged": "judged",
  "statement.verdict": "judged by {judge} on {date}",
  "statement.verdictReason": "judged by {judge} on {date}: {reason}",
  "statement.aJudge": "a judge",
  // When the related thing holds; {from} and {until} are UTC dates (YYYY-MM-DD).
  "statement.validRange": "valid {from} → {until}",
  "statement.validFrom": "valid from {from}",
  "statement.validUntil": "valid until {until}",
  // An evidence quote, in the language's quotation marks.
  "statement.quote": "“{quote}”",
  "statement.partTitle": "(title)",
  "statement.stale": "(source changed)",
  // Evidence quotes beyond the ones the row shows.
  "statement.more": "+{count} more",
  "statement.accept": "Accept",
  "statement.reject": "Reject",
  "statement.rejectOpen": "Reject…",
  "statement.cancel": "Cancel",
  "statement.reasonLabel": "Reason for rejecting",
  "statement.reasonPlaceholder": "why reject?",

  // ---- bulk review of a document's proposals (ProposalReview.tsx, lib/bulkReview.ts) ----
  "bulk.heading": "Proposals from this document ({count})",
  "bulk.selectAllLabel": "select every proposal shown",
  "bulk.allShown": "all shown",
  "bulk.acceptSelected": "Accept selected ({count})",
  "bulk.rejectSelected": "Reject selected…",
  "bulk.acceptAll": "Accept all from this document",
  "bulk.rejectAll": "Reject all…",
  "bulk.reasonLabel": "Reason for rejecting",
  "bulk.reasonPlaceholder": "why reject?",
  // Submits the reason: the dry run counts what the rejection would take.
  "bulk.count": "Count",
  "bulk.cancel": "Cancel",
  "bulk.counting": "counting…",
  "bulk.progress": "ruled {ruled} of {total}…",
  "bulk.ruling": "ruling…",
  "bulk.undo": "Undo",
  "bulk.none": "none",
  // A row's checkbox: {from} and {to} are chunk titles, {kind} the relation kind.
  "bulk.rowLabel": "select {from} {kind} {to}",
  "bulk.nothingToRule": "Nothing to rule: no proposals match.",
  // The line a ruling leaves: the first clause, then the others, joined by "; " and closed with ".".
  "bulk.note.accepted": { one: "Accepted {count} statement", other: "Accepted {count} statements" },
  "bulk.note.rejected": { one: "Rejected {count} statement", other: "Rejected {count} statements" },
  "bulk.note.failed": { one: "{count} did not take the ruling", other: "{count} did not take the ruling" },
  "bulk.note.skipped": { one: "{count} skipped: not yours to rule", other: "{count} skipped: not yours to rule" },
  // The line an undo leaves, built the same way. {errors} is the runtime's refusals.
  "bulk.undo.reverted": { one: "{count} came back to review", other: "{count} came back to review" },
  "bulk.undo.changed": {
    one: "{count} changed since and left as ruled",
    other: "{count} changed since and left as ruled",
  },
  "bulk.undo.errors": "not undone: {errors}",
  // The confirm before a ruling. "all" rules every proposal filed from the
  // document, "picked" the selected rows; the chunked forms rule in {chunks}
  // calls of at most {max} statements each. {n} is the count as plain digits
  // (the plural form follows the same count).
  "bulk.confirm.changed": "The proposals changed since the last count; counted again.",
  "bulk.confirm.accept.picked": { one: "Accept {n} statement?", other: "Accept {n} statements?" },
  "bulk.confirm.accept.all": {
    one: "Accept {n} statement filed from this document?",
    other: "Accept {n} statements filed from this document?",
  },
  "bulk.confirm.accept.pickedChunked": {
    one: "Accept {n} statement, in {chunks} rulings of up to {max}?",
    other: "Accept {n} statements, in {chunks} rulings of up to {max}?",
  },
  "bulk.confirm.accept.allChunked": {
    one: "Accept {n} statement filed from this document, in {chunks} rulings of up to {max}?",
    other: "Accept {n} statements filed from this document, in {chunks} rulings of up to {max}?",
  },
  "bulk.confirm.reject.picked": { one: "Reject {n} statement?", other: "Reject {n} statements?" },
  "bulk.confirm.reject.all": {
    one: "Reject {n} statement filed from this document?",
    other: "Reject {n} statements filed from this document?",
  },
  "bulk.confirm.reject.pickedChunked": {
    one: "Reject {n} statement, in {chunks} rulings of up to {max}?",
    other: "Reject {n} statements, in {chunks} rulings of up to {max}?",
  },
  "bulk.confirm.reject.allChunked": {
    one: "Reject {n} statement filed from this document, in {chunks} rulings of up to {max}?",
    other: "Reject {n} statements filed from this document, in {chunks} rulings of up to {max}?",
  },
  "bulk.confirm.skipped": {
    one: "{count} of them are not yours to rule and will be skipped.",
    other: "{count} of them are not yours to rule and will be skipped.",
  },
  "bulk.confirm.acceptButton": "Accept {n}",
  "bulk.confirm.rejectButton": "Reject {n}",
  "bulk.confirm.cancel": "Cancel",

  // ---- classification (Classification.tsx, lib/classify.ts) ----
  "classify.pending": "Pending classification",
  // {type} is the proposed class name, set in bold.
  "classify.pendingClass": "class {type}",
  // {tags} is the proposed tags, each a chip.
  "classify.pendingTags": "tags {tags}",
  "classify.pendingStatements": { one: "{count} proposed statement", other: "{count} proposed statements" },
  "classify.accept": "Accept",
  "classify.accepting": "Accepting…",
  "classify.dismiss": "Dismiss",
  "classify.close": "Close",
  "classify.heading": "Classify",
  "classify.reportOnly": "report only — nothing written",
  "classify.classifying": "Classifying…",
  "classify.apply": "Apply",
  "classify.applying": "Applying…",
  "classify.applyTitle": "Apply a unique rule match to the document; file everything else for review",
  // The answer's rows.
  "classify.row.class": "class",
  "classify.row.workKey": "work key",
  "classify.row.fields": "fields",
  "classify.row.issuedBy": "issued by",
  "classify.row.concepts": "concepts",
  "classify.row.statements": "statements",
  "classify.written": { one: "{count} written", other: "{count} written" },
  "classify.proposedWait": "(proposed ones wait for review)",
  "classify.quote": "“{quote}”",
  "classify.noChoice": "no choice",
  "classify.neighbours": { one: "{count} neighbour", other: "{count} neighbours" },
  "classify.candidates": { one: "{count} candidate", other: "{count} candidates" },
  // What the answer decided; the "would" forms are a report that wrote nothing.
  "classify.result.classified": "classified",
  "classify.result.wouldClassify": "would be classified",
  "classify.result.proposed": "proposed — waits for review",
  "classify.result.wouldPropose": "would be proposed for review",
  "classify.result.kept": "kept — the type was set by hand",
  "classify.result.unclassified": "unclassified — nothing decided",
  // What became (or would become) of the chosen class.
  "classify.disposition.notApplied": "not applied",
  "classify.disposition.applied": "applied",
  "classify.disposition.wouldApply": "would be applied",
  "classify.disposition.proposed": "proposed",
  "classify.disposition.wouldPropose": "would be proposed",
  // The classify steps; an unknown step shows as it is.
  "classify.step.rules": "Rules",
  "classify.step.vote": "Neighbourhood vote",
  "classify.step.model": "Model",
  // A candidate's detail: a rule's quote and where it matched, a vote's count.
  "classify.candidate.quote": "“{quote}”",
  "classify.candidate.quoteFrom": "“{quote}” ({from})",
  "classify.candidate.votes": { one: "{count} vote", other: "{count} votes" },
  // An accept_classification answer: "Accepted {items}." lists what became live,
  // each item one of classify.accepted.*, joined by ", ".
  "classify.acceptedItems": "Accepted {items}.",
  "classify.accepted.type": "type {type}",
  "classify.accepted.statements": { one: "{count} statement", other: "{count} statements" },
  "classify.accepted.tags": "tags {tags}",
  "classify.accepted.nothing": "Nothing was accepted.",
  "classify.notice.typePending": "The proposed class stays pending: another document already holds its identity.",
  "classify.notice.skippedType": "Class {type} was not applied: it is not a declared document class.",
  "classify.notice.skippedStatements": {
    one: "{count} statement was skipped (already ruled on, or not this document's proposal).",
    other: "{count} statements were skipped (already ruled on, or not this document's proposal).",
  },
  "classify.notice.skippedTags": "Tags not applied (not concepts of the ontology): {tags}.",
  "classify.nothingPending": "Nothing is pending for this document — it may already have been accepted.",

  // ---- changing a subject's type (SubjectTypeModal.tsx) ----
  "subjectType.heading": "Change type",
  // {title} is the subject's title, {key} its natural key (set as code).
  "subjectType.context":
    "“{title}” is a subject ({key}). Its key stays as it is; relations about it are re-checked against the new type.",
  "subjectType.notAnnounced": "The type was changed, but subscribers were not told: {notice}",
  "subjectType.type": "Type",
  "subjectType.loading": "loading types…",
  "subjectType.close": "close",
  "subjectType.cancel": "cancel",
  "subjectType.saving": "saving…",
  "subjectType.submit": "change type",
} as const satisfies Catalog;
