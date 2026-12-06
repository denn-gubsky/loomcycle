import type { Translations } from "@loomcycle/i18n/catalog";
import type { shell as en } from "../en/shell";

// Ukrainian for the app shell (../en/shell.ts). Terms follow the confirmed
// glossary, /loomcycle/docs/i18n-glossary in the loomcycle store.
export const shell: Translations<typeof en> = {
  "shell.authenticating": "Автентифікація…",
  "shell.identityError": "Не вдалося завантажити ваш обліковий запис: {error}",
  "shell.signInAgain": "Увійти знову",
  "shell.loading": "завантаження…",

  "shell.expandMenu": "Розгорнути меню",
  "shell.collapseMenu": "Згорнути меню",
  "shell.collapse": "згорнути",
  "shell.home": "головна сторінка loomcycle",
  "shell.version.unknown": "невідома",
  "shell.version.offline": "немає зв’язку",
  "shell.theme.toLight": "Увімкнути світлу тему",
  "shell.theme.toDark": "Увімкнути темну тему",
  "shell.theme.toggle": "Перемкнути тему",
  "shell.role.superAdmin": "суперадміністратор",
  "shell.role.tenant": "тенант: {tenant}",
  "shell.role.subject": "суб’єкт: {subject}",

  "shell.tenant.label": "тенант",
  "shell.tenant.all": "усі тенанти",
  "shell.tenant.title": "Показати робочий простір одного тенанта; порожнє поле — усі",
  "shell.tenant.clear": "Скинути вибір тенанта (показати всі)",
  "shell.tenant.known": "Відомі тенанти",
  "shell.tenant.showKnown": "Показати відомі тенанти",

  "shell.user.label": "користувач",
  "shell.user.none": "без користувача",
  "shell.user.unavailable": "список користувачів недоступний",
  "shell.user.placeholder": "виберіть або введіть id користувача",
  "shell.user.title": "Виберіть відомого користувача або введіть будь-який id і натисніть Enter",
  "shell.user.known": "Відомі користувачі",
  "shell.user.showKnown": "Показати відомих користувачів",
  "shell.count.runs": {
    one: "{count} запуск",
    few: "{count} запуски",
    many: "{count} запусків",
    other: "{count} запуску",
  },
  "shell.count.running": {
    one: "{count} виконується",
    few: "{count} виконуються",
    many: "{count} виконуються",
    other: "{count} виконується",
  },

  "shell.language.label": "Мова",
  "shell.language.betaMark": "бета",
  "shell.language.beta": "Переклад у бета-версії: ще не перекладені сторінки показано англійською.",

  "console.collapsePane": "Згорнути {label}",
  "console.showPane": "Показати {label}",
  "console.expandRow": "розгорнути",
  "console.collapseRow": "згорнути",
  "console.breadcrumb": "Навігаційний ланцюжок",

  "shell.account.menu": "Обліковий запис",

  "pause.confirm":
    "Призупинити середовище виконання? Кожен активний запуск завершить поточний виклик і зупиниться на наступному кроці; нічого не скасовується. Нові запуски отримуватимуть 503, доки ви не продовжите.",
  "pause.paused": {
    one: "призупинено ({duration} мс, {count} призупинений запуск)",
    few: "призупинено ({duration} мс, {count} призупинені запуски)",
    many: "призупинено ({duration} мс, {count} призупинених запусків)",
    other: "призупинено ({duration} мс, {count} призупиненого запуску)",
  },
  "pause.resumed": {
    one: "продовжено ({count} запуск)",
    few: "продовжено ({count} запуски)",
    many: "продовжено ({count} запусків)",
    other: "продовжено ({count} запуску)",
  },
  "pause.pause": "призупинити",
  "pause.pausing": "призупинення…",
  "pause.pauseTitle":
    "Призупинити середовище виконання: активні запуски зупиняються на наступному кроці, нові відхиляються.",
  "pause.resume": "продовжити",
  "pause.resuming": "продовження…",
  "pause.resumeTitle": "Зняти паузу: призупинені запуски продовжуються, нові знову приймаються.",
  "pause.draining": "завершення…",
  "pause.state.running": "виконується",
  "pause.state.pausing": "призупиняється",
  "pause.state.paused": "призупинено",

  "banner.openMode.lead": "Без автентифікації:",
  "banner.openMode.text":
    "{lead} сервер працює у відкритому режимі, тож ним може користуватися будь-хто, хто має до нього доступ. Задайте {token} або оголосіть {principals} у конфігурації та перезапустіть сервер.",

  "banner.noTrace.lead": {
    one: "Зберігаються запуски агента, який зазвичай нічого не зберігає.",
    few: "Зберігаються запуски агентів, які зазвичай нічого не зберігають.",
    many: "Зберігаються запуски агентів, які зазвичай нічого не зберігають.",
    other: "Зберігаються запуски агентів, які зазвичай нічого не зберігають.",
  },
  "banner.noTrace.entry": "{agent} до {until}",
  "banner.noTrace.entryTenant": "{agent} (тенант {tenant}) до {until}",
  "banner.noTrace.setBy": "увімкнув {who}",
  "banner.noTrace.tail": "Коли налагодження завершиться, видаліть запуски, збережені за цей час.",

  "banner.reauth.lead": {
    one: "Потрібно знову під’єднати обліковий запис.",
    few: "Потрібно знову під’єднати облікові записи.",
    many: "Потрібно знову під’єднати облікові записи.",
    other: "Потрібно знову під’єднати облікові записи.",
  },
  "banner.reauth.refused": {
    one: "До того часу виклики з ним відхиляються.",
    few: "До того часу виклики з ними відхиляються.",
    many: "До того часу виклики з ними відхиляються.",
    other: "До того часу виклики з ними відхиляються.",
  },
  "banner.reauth.reconnect": "Під’єднати знову",

  "error.accessDenied": "Доступ заборонено",
  "error.mayNot": "Вам не дозволено {action} {resource}.",
  "error.deniedBy": "заборонено списком {acl}{version}, правило {rule}",
  "error.noRule": "Жодне правило цього не дозволяє.",
  "error.refused": "Відхилено",
  "error.notPermitted": "Не дозволено",
};
