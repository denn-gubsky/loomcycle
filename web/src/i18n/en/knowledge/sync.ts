import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the Sync panel (RFC IC P4) on a document's page and the folder
// bindings on the Paths page (components/SyncPanel.tsx). Directions, states,
// rules and the report's keys are wire values and stay as the server writes them.
export const knowledgeSync = {
  "knowledge.sync.summary": "Sync: {state} ({source})",
  "knowledge.sync.never": "never",
  "knowledge.sync.remote": "Remote",
  "knowledge.sync.direction": "Direction",
  "knowledge.sync.auto": "syncs on change",
  "knowledge.sync.conflictRule": "Both sides changed",
  "knowledge.sync.lastSync": "Last sync",
  "knowledge.sync.runDirection": "Sync",
  "knowledge.sync.preview": "Preview",
  "knowledge.sync.run": "Sync now",
  "knowledge.sync.fullReport": "Full report",
  "knowledge.sync.conflicts": { one: "{count} open conflict", other: "{count} open conflicts" },
  "knowledge.sync.kept": "both sides hold: {kept}",
  "knowledge.sync.local": "Here",
  "knowledge.sync.remoteSide": "Remote",
  "knowledge.sync.takeLocal": "Keep this side's",
  "knowledge.sync.takeRemote": "Take the remote's",
  "knowledge.sync.folders": "Synced folders",
} as const satisfies Catalog;
