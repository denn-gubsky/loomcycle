import type { Translations } from "@loomcycle/i18n/catalog";
import type { knowledgeSync as en } from "../../en/knowledge/sync";

// Ukrainian for ../../en/knowledge/sync.ts.
export const knowledgeSync: Translations<typeof en> = {
  "knowledge.sync.summary": "Синхронізація: {state} ({source})",
  "knowledge.sync.never": "жодного разу",
  "knowledge.sync.remote": "Віддалена копія",
  "knowledge.sync.direction": "Напрямок",
  "knowledge.sync.auto": "у разі змін",
  "knowledge.sync.conflictRule": "Змінено з обох боків",
  "knowledge.sync.lastSync": "Остання синхронізація",
  "knowledge.sync.runDirection": "Синхронізувати",
  "knowledge.sync.preview": "Попередній перегляд",
  "knowledge.sync.run": "Синхронізувати зараз",
  "knowledge.sync.fullReport": "Повний звіт",
  "knowledge.sync.conflicts": {
    one: "{count} відкритий конфлікт",
    few: "{count} відкриті конфлікти",
    many: "{count} відкритих конфліктів",
    other: "{count} відкритого конфлікту",
  },
  "knowledge.sync.kept": "в обох боків: {kept}",
  "knowledge.sync.local": "Тут",
  "knowledge.sync.remoteSide": "Віддалена копія",
  "knowledge.sync.takeLocal": "Залишити тутешню",
  "knowledge.sync.takeRemote": "Взяти віддалену",
  "knowledge.sync.folders": "Синхронізовані теки",
};
