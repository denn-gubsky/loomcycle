import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the knowledge area's document, path, memory and volume pages
// (RFC HQ P8c): PathTreeView, DocumentsView, VolumesView, VolumeEditModal,
// MemoryEntryEditModal, UserProfileEntry, DocumentAssistantPanel, DocumentChunkTree and the two
// subject panels on a tenant document's page. The explorer and the memory
// browser are packages with their own catalogs; only the Web UI's text around
// them is here. Keys are "knowledge.<component>.<thing>"; ../knowledge.ts joins
// the parts.
//
// A few plurals repeat one form under `one` and `other` ("bound by 1 agents"):
// that is the English the page has always shown, kept as it was; the
// translations agree with the number.
export const knowledgeDocuments = {
  // PathTreeView / DocumentsView.
  "knowledge.paths.loadingStars": "Loading the star map…",
  "knowledge.documents.noId": "No document id in the URL.",

  // UserProfileEntry.
  "knowledge.profile.open": "User profile",
  "knowledge.profile.help": "What your agents know about this user. Nothing is stored until you save; after that, the profile is edited section by section like any document.",
  "knowledge.profile.text": "Profile text (Markdown)",
  "knowledge.profile.savedElsewhere": "A profile was saved in the meantime, so yours was not. Copy your text before you leave this window.",
  "knowledge.profile.openSaved": "Open the saved profile",
  "knowledge.profile.cancel": "Cancel",
  "knowledge.profile.save": "Save",
  "knowledge.profile.saving": "Saving…",

  // VolumesView: the page and the list.
  "knowledge.volumes.title": "Volumes",
  "knowledge.volumes.loadFailed": "Failed to load volumes: {error}",
  "knowledge.volumes.deleteFailed": "Delete failed: {error}",
  "knowledge.volumes.purgeFailed": "Purge failed: {error}",
  "knowledge.volumes.deleteConfirm":
    'Delete (unmap) volume "{name}"? This removes the mapping but LEAVES the files on disk. Use Purge to also delete the directory tree.',
  "knowledge.volumes.count": { one: "{count} volume", other: "{count} volumes" },
  "knowledge.volumes.reload": "Reload the volumes",
  "knowledge.volumes.new": "+ New",
  "knowledge.volumes.newTitle": "Create a dynamic volume for this tenant",
  "knowledge.volumes.newVolume": "+ New volume",
  "knowledge.volumes.listLabel": "volume list",
  "knowledge.volumes.filterPlaceholder": "filter by name or path…",
  "knowledge.volumes.filterLabel": "Filter volumes by name or path",
  "knowledge.volumes.treeLabel": "Volumes",
  "knowledge.volumes.noMatch": "nothing matches the filter",
  "knowledge.volumes.sectionCount": { one: "{count} {section} volumes", other: "{count} {section} volumes" },
  "knowledge.volumes.section.static.label": "static",
  "knowledge.volumes.section.static.about":
    "Operator yaml: the shared bind floor every tenant sees. Read-only here; change the yaml and restart.",
  "knowledge.volumes.section.dynamic.label": "dynamic",
  "knowledge.volumes.section.dynamic.about":
    "This tenant's own volumes, provisioned inside the dynamic root. Delete unmaps (the files stay); Purge deletes the directory tree.",
  "knowledge.volumes.section.ephemeral.label": "ephemeral",
  "knowledge.volumes.section.ephemeral.about":
    "Live, run-scoped volumes: created mid-run, inherited by sub-agents, purged when the run completes. Read-only here.",
  "knowledge.volumes.sectionLead": "{section}: ",
  "knowledge.volumes.boundByHelp":
    "“Bound by” lists the static-config agents that bind a volume; a runtime-created agent may bind one without appearing there.",
  "knowledge.volumes.empty.ephemeral": "No live ephemeral volumes. They appear here while a run that created one is active.",
  "knowledge.volumes.empty.static": "No static volumes in the loomcycle yaml.",
  "knowledge.volumes.empty.dynamic": "No dynamic volumes yet. Create one here.",

  // VolumesView: one row and the detail.
  "knowledge.volumes.mark.default": "default",
  "knowledge.volumes.mark.dynamicRoot": "dynamic root",
  "knowledge.volumes.mark.run": "run {run}",
  "knowledge.volumes.boundByAgents": { one: "bound by {count} agent", other: "bound by {count} agents" },
  "knowledge.volumes.boundByAgentsLabel": { one: "bound by {count} agents", other: "bound by {count} agents" },
  "knowledge.volumes.delete": "Delete",
  "knowledge.volumes.deleteTitle": "Unmap the volume: removes the mapping, keeps the files on disk",
  "knowledge.volumes.purgeAction": "Purge…",
  "knowledge.volumes.purgeTitle": "Destructive: removes the mapping AND deletes the directory tree",
  "knowledge.volumes.field.source": "source",
  "knowledge.volumes.field.path": "path",
  "knowledge.volumes.field.mode": "mode",
  "knowledge.volumes.field.default": "default",
  "knowledge.volumes.field.dynamicRoot": "dynamic root",
  "knowledge.volumes.field.run": "run",
  "knowledge.volumes.field.created": "created",
  "knowledge.volumes.yes": "yes",
  "knowledge.volumes.dynamicRootYes": "yes — dynamic volumes are provisioned inside it",
  "knowledge.volumes.boundBy": "bound by",
  "knowledge.volumes.noBinding": "No static-config agent binds it.",
  "knowledge.volumes.staticOnly": "Static-config agents only: a runtime-created agent may bind this volume without appearing here.",
  "knowledge.volumes.staticOnlyPurge":
    "Static-config agents only: a runtime-created agent may bind this volume without appearing here, so check before a purge.",

  // VolumesView: the purge confirmation.
  "knowledge.volumes.purge.title": "Purge volume · {name}",
  "knowledge.volumes.purge.warning":
    "This is {destructive}. Purge removes the mapping AND recursively deletes the directory tree{path} on disk. This cannot be undone. To unmap without deleting files, use Delete instead. {stillUsed} — that column reflects static-config agents only.",
  "knowledge.volumes.purge.destructive": "destructive",
  "knowledge.volumes.purge.stillUsed": "A runtime-created agent may still be using this volume even if “bound by” shows none",
  "knowledge.volumes.purge.typeName": "Type the volume name {name} to confirm",
  "knowledge.volumes.purge.cancel": "Cancel",
  "knowledge.volumes.purge.submit": "Purge",
  "knowledge.volumes.purge.submitting": "Purging…",

  // VolumeEditModal.
  "knowledge.volumeEdit.title": "Create volume",
  "knowledge.volumeEdit.name": "Name",
  "knowledge.volumeEdit.nameHint": "Lowercase letters, digits, {underscore} and {dash} only (1–64 chars, no leading dot or slash).",
  "knowledge.volumeEdit.nameTaken":
    "A volume named {name} already exists — pick another name (static yaml names and existing dynamic volumes are reserved).",
  "knowledge.volumeEdit.mode": "Mode",
  "knowledge.volumeEdit.modeRw": "rw — read + write (Write/Edit allowed)",
  "knowledge.volumeEdit.modeRo": "ro — read-only (Write/Edit refused)",
  "knowledge.volumeEdit.pathHint":
    "The path is derived by the runtime inside the operator-blessed dynamic root — you choose only the name + mode.",
  "knowledge.volumeEdit.noRoot":
    "No dynamic volume root is configured — an operator must mark a static volume `dynamic_root: true` in the loomcycle yaml before dynamic volumes can be created.",
  "knowledge.volumeEdit.cancel": "Cancel",
  "knowledge.volumeEdit.create": "Create",
  "knowledge.volumeEdit.creating": "Creating…",

  // MemoryEntryEditModal.
  "knowledge.memoryEdit.titleCreate": "Set memory entry",
  "knowledge.memoryEdit.titleEdit": "Edit {entry}",
  "knowledge.memoryEdit.scope": "Scope",
  "knowledge.memoryEdit.scopeId": "Scope ID",
  "knowledge.memoryEdit.key": "Key",
  "knowledge.memoryEdit.value": "Value (JSON — strings must be quoted)",
  "knowledge.memoryEdit.embed": "Embed value (uses configured embedder; may incur cost)",
  "knowledge.memoryEdit.valuePlaceholder": "\"All agents must respect rate limits.\"  or  {json}",
  "knowledge.memoryEdit.ttl": "TTL (seconds; blank = no expiry)",
  "knowledge.memoryEdit.badJson": "Value must be valid JSON. {error}",
  "knowledge.memoryEdit.embedFailed": "Saved, but embedding failed: {warning}",
  "knowledge.memoryEdit.cancel": "Cancel",
  "knowledge.memoryEdit.save": "Save",
  "knowledge.memoryEdit.saving": "Saving…",

  // DocumentAssistantPanel.
  "knowledge.assistant.missing":
    "The Document Assistant needs the {agent} agent. Enable the {bundle} bundle (see its README), then reload.",
  "knowledge.assistant.checking": "Checking assistant…",
  "knowledge.assistant.placeholder": "Ask the assistant to restructure, import, link, or clean up this document…",
  "knowledge.assistant.send": "send",
  "knowledge.assistant.failed": "the assistant run failed",

  // DocumentChunkTree.
  "knowledge.chunkTree.empty": "No chunks.",
  "knowledge.chunkTree.untitled": "(untitled)",
  "knowledge.chunkTree.collapse": "collapse",
  "knowledge.chunkTree.expand": "expand",

  // SubjectMergePanel.
  "knowledge.subjectMerge.summary": "Merge this subject into another…",
  "knowledge.subjectMerge.help":
    "When this subject and another name the same entity, merge this one into the one that stays. Its facts move there, its statements are re-pointed there (the originals kept, expired), and this document stays as a retired pointer to the survivor.",
  "knowledge.subjectMerge.placeholder": "Survivor: document id or natural key (person:ada-lovelace)",
  "knowledge.subjectMerge.merge": "Merge",
  "knowledge.subjectMerge.merging": "Merging…",
  "knowledge.subjectMerge.confirm":
    "Merge this subject into {target}? Its facts and statements move to that subject; this one stays as a retired pointer.",
  "knowledge.subjectMerge.notAnnounced": "Not announced: {reason}",
  "knowledge.subjectMerge.result.merged": "Merged {duplicate} into {survivor}",
  "knowledge.subjectMerge.result.facts": { one: "{count} fact moved", other: "{count} facts moved" },
  "knowledge.subjectMerge.result.repointed": {
    one: "{count} statement re-pointed",
    other: "{count} statements re-pointed",
  },
  "knowledge.subjectMerge.result.retired": { one: "{count} retired", other: "{count} retired" },
  "knowledge.subjectMerge.result.left": { one: "{count} left for the links agent", other: "{count} left for the links agent" },

  // SubjectPrincipalPanel.
  "knowledge.subjectPrincipal.boundTo": "Bound to user {user}",
  "knowledge.subjectPrincipal.clear": "Clear binding",
  "knowledge.subjectPrincipal.clearing": "Clearing…",
  "knowledge.subjectPrincipal.summary": "Bind to a user…",
  "knowledge.subjectPrincipal.help":
    "Record which user of the tenant this subject is. Erasing that user then reports this subject, clears the binding and announces it; the subject and what the tenant knows about it are kept.",
  "knowledge.subjectPrincipal.placeholder": "User: subject id (u-ada)",
  "knowledge.subjectPrincipal.bind": "Bind",
  "knowledge.subjectPrincipal.binding": "Binding…",
  "knowledge.subjectPrincipal.confirmClear":
    "Clear this subject's binding to {user}? Erasing that user will no longer find this subject.",

  // DeletedDocumentsView: the "Recently deleted" page (RFC HW).
  "knowledge.deleted.title": "Recently deleted",
  "knowledge.deleted.back": "Back to documents",
  "knowledge.deleted.link": "Recently deleted",
  "knowledge.deleted.help":
    "A deleted document or section stays here for {days} days and can be restored; then it is removed for good. Until then it holds {held} of this scope's space.",
  "knowledge.deleted.helpLoading": "What this scope's deletes still keep, until they are removed for good.",
  "knowledge.deleted.scope": "Scope",
  "knowledge.deleted.scopeUser": "My documents",
  "knowledge.deleted.scopeTenant": "Tenant documents",
  "knowledge.deleted.empty": "Nothing deleted is waiting here.",
  "knowledge.deleted.colWhat": "Deleted",
  "knowledge.deleted.colDeleted": "When and by whom",
  "knowledge.deleted.colLeft": "Removed in",
  "knowledge.deleted.colHeld": "Space held",
  "knowledge.deleted.chunkOf": "A section of document {document}",
  "knowledge.deleted.daysLeft": { one: "{count} day", other: "{count} days" },
  "knowledge.deleted.chunks": { one: "{count} section", other: "{count} sections" },
  "knowledge.deleted.restore": "Restore",
  "knowledge.deleted.underNewPath": "Restore under a new name…",
  "knowledge.deleted.restoreAs": "Restore here",
  "knowledge.deleted.newPathPlaceholder": "/new/path",
  "knowledge.deleted.truncated": "More deletions than shown; the newest are listed first.",
} as const satisfies Catalog;
