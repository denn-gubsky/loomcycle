import type { Translations } from "@loomcycle/i18n/catalog";
import type { knowledgeSync as en } from "../../en/knowledge/sync";

// Russian for ../../en/knowledge/sync.ts.
export const knowledgeSync: Translations<typeof en> = {
  "knowledge.sync.summary": "Синхронизация: {state} ({source})",
  "knowledge.sync.never": "ни разу",
  "knowledge.sync.remote": "Удалённая копия",
  "knowledge.sync.direction": "Направление",
  "knowledge.sync.auto": "при изменении",
  "knowledge.sync.conflictRule": "Изменено с обеих сторон",
  "knowledge.sync.lastSync": "Последняя синхронизация",
  "knowledge.sync.runDirection": "Синхронизировать",
  "knowledge.sync.preview": "Предпросмотр",
  "knowledge.sync.run": "Синхронизировать сейчас",
  "knowledge.sync.fullReport": "Полный отчёт",
  "knowledge.sync.conflicts": {
    one: "{count} открытый конфликт",
    few: "{count} открытых конфликта",
    many: "{count} открытых конфликтов",
    other: "{count} открытого конфликта",
  },
  "knowledge.sync.kept": "у обеих сторон: {kept}",
  "knowledge.sync.local": "Здесь",
  "knowledge.sync.remoteSide": "Удалённая копия",
  "knowledge.sync.takeLocal": "Оставить здешнюю",
  "knowledge.sync.takeRemote": "Взять удалённую",
  "knowledge.sync.folders": "Синхронизируемые папки",
};
