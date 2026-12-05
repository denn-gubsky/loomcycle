import type { Translations } from "@loomcycle/i18n/catalog";
import type { accessTokens as en } from "../../en/access/tokens";

// Ukrainian for the operator-token manager (TokenManager). Terms follow the glossary,
// /loomcycle/docs/i18n-glossary in the loomcycle store.
export const accessTokens: Translations<typeof en> = {
  "access.tokens.title": "Токени",
  "access.tokens.adminOnly": "токени оператора — лише для адміністратора",
  "access.tokens.count": {
    one: "{count} токен",
    few: "{count} токени",
    many: "{count} токенів",
    other: "{count} токена",
  },
  "access.tokens.reload": "Перезавантажити список токенів",
  "access.tokens.new": "+ Новий",
  "access.tokens.newTitle": "Згенерувати токен",
  "access.tokens.newToken": "+ Новий токен",
  "access.tokens.listLabel": "список токенів",
  "access.tokens.filterPlaceholder":
    "фільтр за назвою, тенантом або суб’єктом…",
  "access.tokens.filterLabel":
    "Фільтрувати токени за назвою, тенантом або суб’єктом",
  "access.tokens.loading": "завантаження…",
  "access.tokens.treeLabel": "Токени",
  "access.tokens.shared": "(спільний)",
  "access.tokens.tenantTitle": "тенант {tenant}",
  "access.tokens.rowTitle": "{name} — суб’єкт {subject}",
  "access.tokens.rowTitleRetired": "{name} — суб’єкт {subject} — архівовано",
  "access.tokens.retired": "архівовано",
  "access.tokens.active": "активний",
  "access.tokens.versions": {
    one: "{count} версія",
    few: "{count} версії",
    many: "{count} версій",
    other: "{count} версії",
  },
  "access.tokens.empty": "токенів ще не випущено",
  "access.tokens.noMatch": "за фільтром нічого не знайдено",
  "access.tokens.confirmRotate":
    "Ротувати токен «{name}» тенанта «{tenant}»? Поточний секрет працює протягом пільгового періоду, а потім перестає. Новий секрет буде показано один раз.",
  "access.tokens.confirmRetire":
    "Архівувати токен «{name}» тенанта «{tenant}»? Його секрет одразу перестане автентифікувати. Цю дію не можна скасувати (щоб замінити його, випустіть новий токен).",
  "access.tokens.rotate": "Ротувати",
  "access.tokens.rotateTitle":
    "Випустити новий секрет; поточний працює протягом пільгового періоду",
  "access.tokens.retire": "Архівувати",
  "access.tokens.retireTitle":
    "Негайно припинити автентифікацію за цим секретом",
  "access.tokens.meta.name": "назва",
  "access.tokens.meta.tenant": "тенант",
  "access.tokens.meta.subject": "суб’єкт",
  "access.tokens.meta.status": "статус",
  "access.tokens.meta.versions": "версії",
  "access.tokens.meta.currentDefId": "id поточного визначення",
  "access.tokens.meta.updated": "оновлено",
  "access.tokens.retiredHelp":
    "Цей токен архівовано: його секрет більше не автентифікує. Щоб замінити його, випустіть новий.",
  "access.tokens.tenantSummary": {
    one: "{count} токен у цьому тенанті, активних: {active}.",
    few: "{count} токени в цьому тенанті, активних: {active}.",
    many: "{count} токенів у цьому тенанті, активних: {active}.",
    other: "{count} токена в цьому тенанті, активних: {active}.",
  },
  "access.tokens.about.mint":
    "Випуск персональних токенів доступу (RFC L). Кожен прив’язує авторитетні {tenant} + {subject} + області. Токен {substrateTenant} дає зовнішньому сервісу повні права в межах власного тенанта. Секрет показується {once}, і отримати його знову неможливо.",
  "access.tokens.about.once": "один раз",
  "access.tokens.about.adminCliOnly": "Токени адміністратора — лише через CLI.",
  "access.tokens.about.admin":
    "{adminCliOnly} Інтерфейс навмисно не випускає токен {substrateAdmin}: це вимикає вхід за {authToken} (захист від блокування під час міграції), а одноразово показаний секрет губиться під час виходу — гарантоване блокування. Створюйте токени адміністратора в CLI, який виводить новий токен, тож доступ зберігається: {command}.",
  "access.tokens.reveal.newFor": "Новий токен для «{name}»",
  "access.tokens.reveal.copy": "копіювати",
  "access.tokens.reveal.copied": "скопійовано ✓",
  "access.tokens.reveal.dismiss": "закрити",
  "access.tokens.reveal.meta":
    "тенант {tenant} · суб’єкт {subject} · області {scopes}",
  "access.tokens.form.newCrumb": "новий токен",
  "access.tokens.form.name": "назва",
  "access.tokens.form.tenant": "тенант",
  "access.tokens.form.subject": "суб’єкт",
  "access.tokens.form.optional": "(необов’язково)",
  "access.tokens.form.pattern": "літери, цифри, _ і - (1–64 символи)",
  "access.tokens.form.scopes": "області",
  "access.tokens.form.operatorKey":
    "{operatorKey} дозволяє токену витрачати API-ключі провайдерів оператора. Це діє лише тоді, коли розгортання працює з {restriction}: не вказуйте його в детальному токені, щоб тенант мусив використовувати власний ключ (облікові дані RFC AR).",
  "access.tokens.form.sharedWorker": "спільний воркер",
  "access.tokens.form.sharedWorkerHint":
    "— обслуговує всі тенанти, а не лише тенант цього токена",
  "access.tokens.form.required": "потрібно вказати назву й тенант",
  "access.tokens.form.scopeRequired": "виберіть принаймні одну область",
  "access.tokens.form.working": "Виконується…",
  "access.tokens.form.generate": "Згенерувати токен",
  "access.tokens.form.cancel": "Скасувати",
};
