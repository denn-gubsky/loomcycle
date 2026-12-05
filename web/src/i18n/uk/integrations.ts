import type { Translations } from "@loomcycle/i18n/catalog";
import type { integrations as en } from "../en/integrations";

// Ukrainian for the Integrations page (../en/integrations.ts). Terms follow the
// confirmed glossary, /loomcycle/docs/i18n-glossary in the loomcycle store.
export const integrations: Translations<typeof en> = {
  "integrations.title": "Інтеграції",
  "integrations.count": {
    one: "{count} інтеграція",
    few: "{count} інтеграції",
    many: "{count} інтеграцій",
    other: "{count} інтеграції",
  },
  "integrations.reload": "Оновити інтеграції",
  "integrations.listLabel": "список інтеграцій",
  "integrations.filterPlaceholder": "фільтр за назвою…",
  "integrations.filterLabel": "Фільтрувати інтеграції за назвою",
  "integrations.familyCount": "{family}: {count}",
  "integrations.rowTitleActive": {
    one: "{name} — {count} версія, остання v{latest}",
    few: "{name} — {count} версії, остання v{latest}",
    many: "{name} — {count} версій, остання v{latest}",
    other: "{name} — {count} версії, остання v{latest}",
  },
  "integrations.rowTitleNoActive": {
    one: "{name} — {count} версія, жодна не активна",
    few: "{name} — {count} версії, жодна не активна",
    many: "{name} — {count} версій, жодна не активна",
    other: "{name} — {count} версії, жодна не активна",
  },
  "integrations.versionCount": {
    one: "{count} версія",
    few: "{count} версії",
    many: "{count} версій",
    other: "{count} версії",
  },
  "integrations.noActive": "немає активної",
  "integrations.noMatch": "за фільтром нічого не знайдено",
  "integrations.intro":
    "Те, що з’єднує це середовище виконання із зовнішнім світом. Виберіть ліворуч сімейство, щоб побачити, що це таке, і створити нове, або інтеграцію, щоб побачити її визначення та версії.",
  "integrations.loadFailed": "Не вдалося завантажити інтеграції: {error}",
  "integrations.confirmRetire":
    "Архівувати {name} v{version}? Версія залишиться в списку версій і доступною для перегляду, але перестане бути активною.",
  "integrations.retireFailed": "Не вдалося архівувати: {error}",

  "integrations.family.webhooks": "вебхуки",
  "integrations.family.webhooks.about":
    "Вхідні HTTP-точки: кожна перевірена доставка запускає агента, публікує в канал або пробуджує команду.",
  "integrations.family.webhooks.new": "+ Новий вебхук",
  "integrations.family.a2a-server-cards": "картки сервера A2A",
  "integrations.family.a2a-server-cards.about":
    "Що це середовище виконання відкриває партнерам A2A: агентів, яких воно обслуговує, і як автентифікуються абоненти.",
  "integrations.family.a2a-server-cards.new": "+ Нова картка сервера A2A",
  "integrations.family.a2a-agents": "агенти A2A",
  "integrations.family.a2a-agents.about":
    "Віддалені партнери A2A, яких можуть викликати тутешні агенти, з їхньою карткою, кінцевою точкою та обліковими даними.",
  "integrations.family.a2a-agents.new": "+ Новий агент A2A",
  "integrations.family.memory-backends": "сховища пам’яті",
  "integrations.family.memory-backends.about":
    "Підключувані сховища пам’яті: де інструмент Memory зберігає й пригадує спогади, коли не у власному сховищі середовища виконання.",
  "integrations.family.memory-backends.new": "+ Нове сховище пам’яті",
  "integrations.family.document-sources": "джерела документів",
  "integrations.family.document-sources.about":
    "Віддалені сховища документів, зареєстровані за назвою, документи яких можуть читати агенти.",
  "integrations.family.document-sources.new": "+ Нове джерело документів",

  "integrations.overview.none":
    "Поки що не оголошено жодного. Створіть тут, інструментом {tool} ({route}) або в loomcycle.yaml.",
  "integrations.overview.some": {
    one: "Оголошено {count}. Виберіть одне ліворуч, щоб побачити його визначення та версії.",
    few: "Оголошено {count}. Виберіть одне ліворуч, щоб побачити його визначення та версії.",
    many: "Оголошено {count}. Виберіть одне ліворуч, щоб побачити його визначення та версії.",
    other: "Оголошено {count}. Виберіть одне ліворуч, щоб побачити його визначення та версії.",
  },

  "integrations.detail.editTitle": "Створити форк v{version} як нову версію (її буде активовано, якщо не вказати інакше)",
  "integrations.detail.edit": "Редагувати v{version}",
  "integrations.detail.retireTitle":
    "Архівувати v{version}: версія залишиться в списку версій, але перестане бути активною",
  "integrations.detail.retire": "Архівувати",
  "integrations.detail.loadFailed": "Не вдалося завантажити версії: {error}",
  "integrations.detail.loading": "завантаження…",
  "integrations.detail.noVersions": "Для цієї назви не видно жодної версії.",
  "integrations.detail.active": "активна",
  "integrations.detail.retired": "архівовано",
  "integrations.detail.notActive": "не активна версія",
  "integrations.detail.noneActive": "жодна версія не активна",
  "integrations.detail.tenant": "тенант {tenant}",
  "integrations.detail.created": "створено",
  "integrations.detail.createdBy": "автор",
  "integrations.detail.forkedFrom": "форк від",
  "integrations.detail.definition": "визначення",
  "integrations.detail.versions": "версії: {count}",
  "integrations.detail.versionsLabel": "Версії",
  "integrations.detail.fromYaml": "з yaml",
  "integrations.detail.rollBack":
    "Щоб відкотитися, відкрийте старішу версію та відредагуйте її з позначкою «Активувати одразу».",

  "integrations.def.description": "опис",
  "integrations.def.events": "події",
  "integrations.def.filters": "фільтри",
  "integrations.def.capabilities": "можливості",
  "integrations.def.ownShapes": "{key} (власні)",
  "integrations.def.providerDefault": "(типово для провайдера)",
  "integrations.def.hooks": "хуки {key}",
  "integrations.def.unnamed": "(без назви)",
  "integrations.def.required": "{id} (обов’язкова)",
  "integrations.def.deliveries": "доставки",
  "integrations.def.deliveriesUnread": "не вдалося прочитати",
  "integrations.def.deliveriesAll": "доставки (усі репліки, із запізненням до 30 с)",
  "integrations.def.deliveriesLast": "доставки востаннє записано",
  "integrations.def.delivery.accepted": "прийнято {count}",
  "integrations.def.delivery.duplicate": "дублікати {count}",
  "integrations.def.delivery.ping": "пінг {count}",
  "integrations.def.delivery.ignored": "проігноровано {count}",
  "integrations.def.delivery.filtered": "відфільтровано {count}",
  "integrations.def.delivery.refused": "відхилено: {why} {count}",
  "integrations.def.delivery.other": "інше: {why} {count}",
};
