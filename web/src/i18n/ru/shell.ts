import type { Translations } from "@loomcycle/i18n/catalog";
import type { shell as en } from "../en/shell";

// Russian for the app shell (../en/shell.ts). Terms follow the confirmed
// glossary, /loomcycle/docs/i18n-glossary in the loomcycle store.
export const shell: Translations<typeof en> = {
  "shell.authenticating": "Аутентификация…",
  "shell.identityError": "Не удалось загрузить вашу учетную запись: {error}",
  "shell.signInAgain": "Войти снова",
  "shell.loading": "загрузка…",

  "shell.expandMenu": "Развернуть меню",
  "shell.collapseMenu": "Свернуть меню",
  "shell.collapse": "свернуть",
  "shell.home": "главная страница loomcycle",
  "shell.version.unknown": "неизвестна",
  "shell.version.offline": "нет связи",
  "shell.theme.toLight": "Включить светлую тему",
  "shell.theme.toDark": "Включить темную тему",
  "shell.theme.toggle": "Переключить тему",
  "shell.role.superAdmin": "суперадминистратор",
  "shell.role.tenant": "тенант: {tenant}",
  "shell.role.subject": "субъект: {subject}",

  "shell.tenant.label": "тенант",
  "shell.tenant.all": "все тенанты",
  "shell.tenant.title": "Показать рабочее пространство одного тенанта; пустое поле — все",
  "shell.tenant.clear": "Сбросить выбор тенанта (показать все)",
  "shell.tenant.known": "Известные тенанты",
  "shell.tenant.showKnown": "Показать известные тенанты",

  "shell.user.label": "пользователь",
  "shell.user.none": "без пользователя",
  "shell.user.unavailable": "список пользователей недоступен",
  "shell.user.placeholder": "выберите или введите id пользователя",
  "shell.user.title": "Выберите известного пользователя или введите любой id и нажмите Enter",
  "shell.user.known": "Известные пользователи",
  "shell.user.showKnown": "Показать известных пользователей",
  "shell.count.runs": {
    one: "{count} запуск",
    few: "{count} запуска",
    many: "{count} запусков",
    other: "{count} запуска",
  },
  "shell.count.running": {
    one: "{count} выполняется",
    few: "{count} выполняются",
    many: "{count} выполняются",
    other: "{count} выполняется",
  },

  "shell.language.label": "Язык",
  "shell.language.betaMark": "бета",
  "shell.language.beta": "Перевод в бета-версии: еще не переведенные страницы показаны на английском.",

  "console.collapsePane": "Свернуть {label}",
  "console.showPane": "Показать {label}",
  "console.expandRow": "развернуть",
  "console.collapseRow": "свернуть",
  "console.breadcrumb": "Навигационная цепочка",

  "shell.account.menu": "Учетная запись",

  "pause.confirm":
    "Приостановить среду выполнения? Каждый активный запуск завершит текущий вызов и остановится на следующем шаге; ничего не отменяется. Новые запуски будут получать 503, пока вы не продолжите.",
  "pause.paused": {
    one: "приостановлено ({duration} мс, {count} приостановленный запуск)",
    few: "приостановлено ({duration} мс, {count} приостановленных запуска)",
    many: "приостановлено ({duration} мс, {count} приостановленных запусков)",
    other: "приостановлено ({duration} мс, {count} приостановленного запуска)",
  },
  "pause.resumed": {
    one: "продолжено ({count} запуск)",
    few: "продолжено ({count} запуска)",
    many: "продолжено ({count} запусков)",
    other: "продолжено ({count} запуска)",
  },
  "pause.pause": "приостановить",
  "pause.pausing": "приостановка…",
  "pause.pauseTitle":
    "Приостановить среду выполнения: активные запуски останавливаются на следующем шаге, новые отклоняются.",
  "pause.resume": "продолжить",
  "pause.resuming": "продолжение…",
  "pause.resumeTitle": "Снять паузу: приостановленные запуски продолжаются, новые снова принимаются.",
  "pause.draining": "завершение…",
  "pause.state.running": "выполняется",
  "pause.state.pausing": "приостанавливается",
  "pause.state.paused": "приостановлено",

  "banner.openMode.lead": "Без аутентификации:",
  "banner.openMode.text":
    "{lead} сервер работает в открытом режиме, поэтому им может пользоваться любой, у кого есть к нему доступ. Задайте {token} или объявите {principals} в конфигурации и перезапустите сервер.",

  "banner.noTrace.lead": {
    one: "Сохраняются запуски агента, который обычно ничего не сохраняет.",
    few: "Сохраняются запуски агентов, которые обычно ничего не сохраняют.",
    many: "Сохраняются запуски агентов, которые обычно ничего не сохраняют.",
    other: "Сохраняются запуски агентов, которые обычно ничего не сохраняют.",
  },
  "banner.noTrace.entry": "{agent} до {until}",
  "banner.noTrace.entryTenant": "{agent} (тенант {tenant}) до {until}",
  "banner.noTrace.setBy": "включил {who}",
  "banner.noTrace.tail": "Когда отладка закончится, удалите запуски, сохраненные за это время.",

  "banner.reauth.lead": {
    one: "Нужно заново подключить учетную запись.",
    few: "Нужно заново подключить учетные записи.",
    many: "Нужно заново подключить учетные записи.",
    other: "Нужно заново подключить учетные записи.",
  },
  "banner.reauth.refused": {
    one: "До тех пор вызовы с ним отклоняются.",
    few: "До тех пор вызовы с ними отклоняются.",
    many: "До тех пор вызовы с ними отклоняются.",
    other: "До тех пор вызовы с ними отклоняются.",
  },
  "banner.reauth.reconnect": "Подключить заново",

  "error.accessDenied": "Доступ запрещен",
  "error.mayNot": "Вам не разрешено {action} {resource}.",
  "error.deniedBy": "запрещено списком {acl}{version}, правило {rule}",
  "error.noRule": "Ни одно правило этого не разрешает.",
  "error.refused": "Отклонено",
  "error.notPermitted": "Не разрешено",
};
