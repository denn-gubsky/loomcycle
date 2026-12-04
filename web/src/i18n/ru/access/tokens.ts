import type { Translations } from "@loomcycle/i18n/catalog";
import type { accessTokens as en } from "../../en/access/tokens";

// Russian for the operator-token manager (TokenManager). Terms follow the glossary,
// /loomcycle/docs/i18n-glossary in the loomcycle store.
export const accessTokens: Translations<typeof en> = {
  "access.tokens.title": "Токены",
  "access.tokens.adminOnly": "токены оператора — только для администратора",
  "access.tokens.count": {
    one: "{count} токен",
    few: "{count} токена",
    many: "{count} токенов",
    other: "{count} токена",
  },
  "access.tokens.reload": "Перезагрузить список токенов",
  "access.tokens.new": "+ Новый",
  "access.tokens.newTitle": "Сгенерировать токен",
  "access.tokens.newToken": "+ Новый токен",
  "access.tokens.listLabel": "список токенов",
  "access.tokens.filterPlaceholder": "фильтр по имени, тенанту или субъекту…",
  "access.tokens.filterLabel":
    "Фильтровать токены по имени, тенанту или субъекту",
  "access.tokens.loading": "загрузка…",
  "access.tokens.treeLabel": "Токены",
  "access.tokens.shared": "(общий)",
  "access.tokens.tenantTitle": "тенант {tenant}",
  "access.tokens.rowTitle": "{name} — субъект {subject}",
  "access.tokens.rowTitleRetired": "{name} — субъект {subject} — архивировано",
  "access.tokens.retired": "архивировано",
  "access.tokens.active": "активен",
  "access.tokens.versions": {
    one: "{count} версия",
    few: "{count} версии",
    many: "{count} версий",
    other: "{count} версии",
  },
  "access.tokens.empty": "токены еще не выпущены",
  "access.tokens.noMatch": "по фильтру ничего не найдено",
  "access.tokens.confirmRotate":
    "Ротировать токен «{name}» тенанта «{tenant}»? Текущий секрет работает в течение льготного периода, а затем перестает. Новый секрет будет показан один раз.",
  "access.tokens.confirmRetire":
    "Архивировать токен «{name}» тенанта «{tenant}»? Его секрет сразу перестанет проходить аутентификацию. Это действие нельзя отменить (чтобы заменить его, выпустите новый токен).",
  "access.tokens.rotate": "Ротировать",
  "access.tokens.rotateTitle":
    "Выпустить новый секрет; текущий работает в течение льготного периода",
  "access.tokens.retire": "Архивировать",
  "access.tokens.retireTitle":
    "Немедленно прекратить аутентификацию по этому секрету",
  "access.tokens.meta.name": "имя",
  "access.tokens.meta.tenant": "тенант",
  "access.tokens.meta.subject": "субъект",
  "access.tokens.meta.status": "статус",
  "access.tokens.meta.versions": "версии",
  "access.tokens.meta.currentDefId": "id текущего определения",
  "access.tokens.meta.updated": "обновлен",
  "access.tokens.retiredHelp":
    "Этот токен архивирован: его секрет больше не проходит аутентификацию. Чтобы заменить его, выпустите новый.",
  "access.tokens.tenantSummary": {
    one: "{count} токен в этом тенанте, активных: {active}.",
    few: "{count} токена в этом тенанте, активных: {active}.",
    many: "{count} токенов в этом тенанте, активных: {active}.",
    other: "{count} токена в этом тенанте, активных: {active}.",
  },
  "access.tokens.about.mint":
    "Выпуск персональных токенов доступа (RFC L). Каждый привязывает авторитетные {tenant} + {subject} + области. Токен {substrateTenant} дает внешнему сервису полные права в пределах собственного тенанта. Секрет показывается {once}, и получить его снова невозможно.",
  "access.tokens.about.once": "один раз",
  "access.tokens.about.adminCliOnly":
    "Токены администратора — только через CLI.",
  "access.tokens.about.admin":
    "{adminCliOnly} Интерфейс намеренно не выпускает токен {substrateAdmin}: это отключает вход по {authToken} (защита от блокировки при миграции), а однократно показанный секрет теряется при выходе — гарантированная блокировка. Создавайте токены администратора в CLI, который выводит новый токен, так что доступ сохраняется: {command}.",
  "access.tokens.reveal.newFor": "Новый токен для «{name}»",
  "access.tokens.reveal.copy": "копировать",
  "access.tokens.reveal.copied": "скопировано ✓",
  "access.tokens.reveal.dismiss": "закрыть",
  "access.tokens.reveal.meta":
    "тенант {tenant} · субъект {subject} · области {scopes}",
  "access.tokens.form.newCrumb": "новый токен",
  "access.tokens.form.name": "имя",
  "access.tokens.form.tenant": "тенант",
  "access.tokens.form.subject": "субъект",
  "access.tokens.form.optional": "(необязательно)",
  "access.tokens.form.pattern": "буквы, цифры, _ и - (1–64 символа)",
  "access.tokens.form.scopes": "области",
  "access.tokens.form.operatorKey":
    "{operatorKey} позволяет токену тратить API-ключи провайдеров оператора. Это действует, только когда развертывание работает с {restriction}: не указывайте его в детальном токене, чтобы тенант был обязан использовать собственный ключ (учетные данные RFC AR).",
  "access.tokens.form.sharedWorker": "общий воркер",
  "access.tokens.form.sharedWorkerHint":
    "— обслуживает все тенанты, а не только тенант этого токена",
  "access.tokens.form.required": "нужно указать имя и тенант",
  "access.tokens.form.scopeRequired": "выберите хотя бы одну область",
  "access.tokens.form.working": "Выполняется…",
  "access.tokens.form.generate": "Сгенерировать токен",
  "access.tokens.form.cancel": "Отмена",
};
