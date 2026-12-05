import type { Translations } from "@loomcycle/i18n/catalog";
import type { integrations as en } from "../en/integrations";

// Russian for the Integrations page (../en/integrations.ts). Terms follow the
// confirmed glossary, /loomcycle/docs/i18n-glossary in the loomcycle store.
export const integrations: Translations<typeof en> = {
  "integrations.title": "Интеграции",
  "integrations.count": {
    one: "{count} интеграция",
    few: "{count} интеграции",
    many: "{count} интеграций",
    other: "{count} интеграции",
  },
  "integrations.reload": "Обновить интеграции",
  "integrations.listLabel": "список интеграций",
  "integrations.filterPlaceholder": "фильтр по названию…",
  "integrations.filterLabel": "Фильтровать интеграции по названию",
  "integrations.familyCount": "{family}: {count}",
  "integrations.rowTitleActive": {
    one: "{name} — {count} версия, последняя v{latest}",
    few: "{name} — {count} версии, последняя v{latest}",
    many: "{name} — {count} версий, последняя v{latest}",
    other: "{name} — {count} версии, последняя v{latest}",
  },
  "integrations.rowTitleNoActive": {
    one: "{name} — {count} версия, ни одна не активна",
    few: "{name} — {count} версии, ни одна не активна",
    many: "{name} — {count} версий, ни одна не активна",
    other: "{name} — {count} версии, ни одна не активна",
  },
  "integrations.versionCount": {
    one: "{count} версия",
    few: "{count} версии",
    many: "{count} версий",
    other: "{count} версии",
  },
  "integrations.noActive": "нет активной",
  "integrations.noMatch": "по фильтру ничего не найдено",
  "integrations.intro":
    "То, что связывает эту среду выполнения с внешним миром. Выберите слева семейство, чтобы увидеть, что это такое, и создать новое, или интеграцию, чтобы увидеть ее определение и версии.",
  "integrations.loadFailed": "Не удалось загрузить интеграции: {error}",
  "integrations.confirmRetire":
    "Архивировать {name} v{version}? Версия останется в списке версий и доступной для просмотра, но перестанет быть активной.",
  "integrations.retireFailed": "Не удалось архивировать: {error}",

  "integrations.family.webhooks": "вебхуки",
  "integrations.family.webhooks.about":
    "Входящие HTTP-точки: каждая проверенная доставка запускает агента, публикует в канал или будит команду.",
  "integrations.family.webhooks.new": "+ Новый вебхук",
  "integrations.family.a2a-server-cards": "карточки сервера A2A",
  "integrations.family.a2a-server-cards.about":
    "Что эта среда выполнения открывает партнерам A2A: агентов, которых она обслуживает, и как аутентифицируются вызывающие.",
  "integrations.family.a2a-server-cards.new": "+ Новая карточка сервера A2A",
  "integrations.family.a2a-agents": "агенты A2A",
  "integrations.family.a2a-agents.about":
    "Удаленные партнеры A2A, которых могут вызывать здешние агенты, с их карточкой, конечной точкой и учетными данными.",
  "integrations.family.a2a-agents.new": "+ Новый агент A2A",
  "integrations.family.memory-backends": "хранилища памяти",
  "integrations.family.memory-backends.about":
    "Подключаемые хранилища памяти: где инструмент Memory хранит и вспоминает воспоминания, когда не в собственном хранилище среды выполнения.",
  "integrations.family.memory-backends.new": "+ Новое хранилище памяти",
  "integrations.family.document-sources": "источники документов",
  "integrations.family.document-sources.about":
    "Удаленные хранилища документов, зарегистрированные по названию, документы которых могут читать агенты.",
  "integrations.family.document-sources.new": "+ Новый источник документов",

  "integrations.overview.none":
    "Пока не объявлено ни одного. Создайте здесь, инструментом {tool} ({route}) или в loomcycle.yaml.",
  "integrations.overview.some": {
    one: "Объявлено: {count}. Выберите одно слева, чтобы увидеть его определение и версии.",
    few: "Объявлено: {count}. Выберите одно слева, чтобы увидеть его определение и версии.",
    many: "Объявлено: {count}. Выберите одно слева, чтобы увидеть его определение и версии.",
    other: "Объявлено: {count}. Выберите одно слева, чтобы увидеть его определение и версии.",
  },

  "integrations.detail.editTitle": "Создать форк v{version} как новую версию (она будет активирована, если не указать иное)",
  "integrations.detail.edit": "Редактировать v{version}",
  "integrations.detail.retireTitle":
    "Архивировать v{version}: версия останется в списке версий, но перестанет быть активной",
  "integrations.detail.retire": "Архивировать",
  "integrations.detail.loadFailed": "Не удалось загрузить версии: {error}",
  "integrations.detail.loading": "загрузка…",
  "integrations.detail.noVersions": "Для этого названия не видно ни одной версии.",
  "integrations.detail.active": "активна",
  "integrations.detail.retired": "архивировано",
  "integrations.detail.notActive": "не активная версия",
  "integrations.detail.noneActive": "ни одна версия не активна",
  "integrations.detail.tenant": "тенант {tenant}",
  "integrations.detail.created": "создано",
  "integrations.detail.createdBy": "автор",
  "integrations.detail.forkedFrom": "форк от",
  "integrations.detail.definition": "определение",
  "integrations.detail.versions": "версии: {count}",
  "integrations.detail.versionsLabel": "Версии",
  "integrations.detail.fromYaml": "из yaml",
  "integrations.detail.rollBack":
    "Чтобы откатиться, откройте более старую версию и отредактируйте ее с отметкой «Активировать сразу».",

  "integrations.def.description": "описание",
  "integrations.def.events": "события",
  "integrations.def.filters": "фильтры",
  "integrations.def.capabilities": "возможности",
  "integrations.def.ownShapes": "{key} (собственные)",
  "integrations.def.providerDefault": "(по умолчанию для провайдера)",
  "integrations.def.hooks": "хуки {key}",
  "integrations.def.unnamed": "(без названия)",
  "integrations.def.required": "{id} (обязательный)",
  "integrations.def.deliveries": "доставки",
  "integrations.def.deliveriesUnread": "не удалось прочитать",
  "integrations.def.deliveriesAll": "доставки (все реплики, с задержкой до 30 с)",
  "integrations.def.deliveriesLast": "доставки последний раз записаны",
  "integrations.def.delivery.accepted": "принято {count}",
  "integrations.def.delivery.duplicate": "дубликаты {count}",
  "integrations.def.delivery.ping": "пинг {count}",
  "integrations.def.delivery.ignored": "проигнорировано {count}",
  "integrations.def.delivery.filtered": "отфильтровано {count}",
  "integrations.def.delivery.refused": "отклонено: {why} {count}",
  "integrations.def.delivery.other": "другое: {why} {count}",
};
