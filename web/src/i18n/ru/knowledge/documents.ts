import type { Translations } from "@loomcycle/i18n/catalog";
import type { knowledgeDocuments as en } from "../../en/knowledge/documents";

// Russian for ../../en/knowledge/documents.ts. Terms follow the confirmed
// glossary, /loomcycle/docs/i18n-glossary in the loomcycle store. "Purge" (a
// volume's directory tree deleted with it) is «Стереть», kept apart from
// "Delete" (unmap only), «Удалить».
export const knowledgeDocuments: Translations<typeof en> = {
  "knowledge.paths.loadingStars": "Загрузка звездной карты…",
  "knowledge.documents.noId": "В URL нет идентификатора документа.",

  // UserProfileEntry.
  "knowledge.profile.open": "Профиль пользователя",
  "knowledge.profile.help": "Что ваши агенты знают об этом пользователе. До сохранения ничего не записывается; потом профиль редактируется по разделам, как любой документ.",
  "knowledge.profile.text": "Текст профиля (Markdown)",
  "knowledge.profile.savedElsewhere": "Тем временем профиль уже был сохранен, поэтому ваш не записан. Скопируйте свой текст, прежде чем закрыть это окно.",
  "knowledge.profile.openSaved": "Открыть сохраненный профиль",
  "knowledge.profile.cancel": "Отмена",
  "knowledge.profile.save": "Сохранить",
  "knowledge.profile.saving": "Сохранение…",

  "knowledge.volumes.title": "Тома",
  "knowledge.volumes.loadFailed": "Не удалось загрузить тома: {error}",
  "knowledge.volumes.deleteFailed": "Не удалось удалить: {error}",
  "knowledge.volumes.purgeFailed": "Не удалось стереть: {error}",
  "knowledge.volumes.deleteConfirm":
    "Удалить (отсоединить) том «{name}»? Это убирает сопоставление, но ОСТАВЛЯЕТ файлы на диске. Чтобы удалить и дерево каталогов, используйте «Стереть».",
  "knowledge.volumes.count": {
    one: "{count} том",
    few: "{count} тома",
    many: "{count} томов",
    other: "{count} тома",
  },
  "knowledge.volumes.reload": "Обновить тома",
  "knowledge.volumes.new": "+ Создать",
  "knowledge.volumes.newTitle": "Создать динамический том для этого тенанта",
  "knowledge.volumes.newVolume": "+ Новый том",
  "knowledge.volumes.listLabel": "список томов",
  "knowledge.volumes.filterPlaceholder": "фильтр по имени или пути…",
  "knowledge.volumes.filterLabel": "Фильтровать тома по имени или пути",
  "knowledge.volumes.treeLabel": "Тома",
  "knowledge.volumes.noMatch": "по фильтру ничего не найдено",
  "knowledge.volumes.sectionCount": {
    one: "{count} том ({section})",
    few: "{count} тома ({section})",
    many: "{count} томов ({section})",
    other: "{count} тома ({section})",
  },
  "knowledge.volumes.section.static.label": "статические",
  "knowledge.volumes.section.static.about":
    "yaml оператора: общая основа подключений, которую видит каждый тенант. Здесь только для чтения; измените yaml и перезапустите.",
  "knowledge.volumes.section.dynamic.label": "динамические",
  "knowledge.volumes.section.dynamic.about":
    "Собственные тома этого тенанта, созданные внутри динамического корня. «Удалить» отсоединяет том (файлы остаются); «Стереть» удаляет дерево каталогов.",
  "knowledge.volumes.section.ephemeral.label": "временные",
  "knowledge.volumes.section.ephemeral.about":
    "Живые тома в рамках запуска: создаются во время запуска, наследуются субагентами, стираются, когда запуск завершается. Здесь только для чтения.",
  "knowledge.volumes.sectionLead": "{section}: ",
  "knowledge.volumes.boundByHelp":
    "«Подключают» перечисляет агентов из статической конфигурации, которые подключают том; агент, созданный во время работы, может подключить том, не появившись здесь.",
  "knowledge.volumes.empty.ephemeral": "Живых временных томов нет. Они появляются здесь, пока активен запуск, который их создал.",
  "knowledge.volumes.empty.static": "В yaml loomcycle нет статических томов.",
  "knowledge.volumes.empty.dynamic": "Динамических томов пока нет. Создайте первый здесь.",

  "knowledge.volumes.mark.default": "по умолчанию",
  "knowledge.volumes.mark.dynamicRoot": "динамический корень",
  "knowledge.volumes.mark.run": "запуск {run}",
  "knowledge.volumes.boundByAgents": {
    one: "подключает {count} агент",
    few: "подключают {count} агента",
    many: "подключают {count} агентов",
    other: "подключают {count} агента",
  },
  "knowledge.volumes.boundByAgentsLabel": {
    one: "подключает {count} агент",
    few: "подключают {count} агента",
    many: "подключают {count} агентов",
    other: "подключают {count} агента",
  },
  "knowledge.volumes.delete": "Удалить",
  "knowledge.volumes.deleteTitle": "Отсоединить том: убирает сопоставление, файлы на диске остаются",
  "knowledge.volumes.purgeAction": "Стереть…",
  "knowledge.volumes.purgeTitle": "Необратимо: убирает сопоставление И удаляет дерево каталогов",
  "knowledge.volumes.field.source": "источник",
  "knowledge.volumes.field.path": "путь",
  "knowledge.volumes.field.mode": "режим",
  "knowledge.volumes.field.default": "по умолчанию",
  "knowledge.volumes.field.dynamicRoot": "динамический корень",
  "knowledge.volumes.field.run": "запуск",
  "knowledge.volumes.field.created": "создан",
  "knowledge.volumes.yes": "да",
  "knowledge.volumes.dynamicRootYes": "да — динамические тома создаются внутри него",
  "knowledge.volumes.boundBy": "подключают",
  "knowledge.volumes.noBinding": "Ни один агент из статической конфигурации его не подключает.",
  "knowledge.volumes.staticOnly":
    "Только агенты из статической конфигурации: агент, созданный во время работы, может подключить этот том, не появившись здесь.",
  "knowledge.volumes.staticOnlyPurge":
    "Только агенты из статической конфигурации: агент, созданный во время работы, может подключить этот том, не появившись здесь, поэтому проверьте перед стиранием.",

  "knowledge.volumes.purge.title": "Стереть том · {name}",
  "knowledge.volumes.purge.warning":
    "Это действие {destructive}. «Стереть» убирает сопоставление И рекурсивно удаляет дерево каталогов{path} на диске. Отменить это невозможно. Чтобы отсоединить том без удаления файлов, используйте «Удалить». {stillUsed} — этот столбец показывает только агентов из статической конфигурации.",
  "knowledge.volumes.purge.destructive": "необратимо",
  "knowledge.volumes.purge.stillUsed":
    "Агент, созданный во время работы, может все еще использовать этот том, даже если в «Подключают» никого нет",
  "knowledge.volumes.purge.typeName": "Введите имя тома {name} для подтверждения",
  "knowledge.volumes.purge.cancel": "Отмена",
  "knowledge.volumes.purge.submit": "Стереть",
  "knowledge.volumes.purge.submitting": "Стирание…",

  "knowledge.volumeEdit.title": "Создать том",
  "knowledge.volumeEdit.name": "Имя",
  "knowledge.volumeEdit.nameHint":
    "Только строчные латинские буквы, цифры, {underscore} и {dash} (1–64 символа, без точки или косой черты в начале).",
  "knowledge.volumeEdit.nameTaken":
    "Том с именем {name} уже существует — выберите другое имя (имена из статического yaml и существующих динамических томов заняты).",
  "knowledge.volumeEdit.mode": "Режим",
  "knowledge.volumeEdit.modeRw": "rw — чтение и запись (Write/Edit разрешены)",
  "knowledge.volumeEdit.modeRo": "ro — только чтение (Write/Edit запрещены)",
  "knowledge.volumeEdit.pathHint":
    "Путь определяет среда выполнения внутри динамического корня, разрешенного оператором, — вы выбираете только имя и режим.",
  "knowledge.volumeEdit.noRoot":
    "Динамический корень томов не настроен — оператор должен отметить статический том `dynamic_root: true` в yaml loomcycle, прежде чем можно будет создавать динамические тома.",
  "knowledge.volumeEdit.cancel": "Отмена",
  "knowledge.volumeEdit.create": "Создать",
  "knowledge.volumeEdit.creating": "Создание…",

  "knowledge.memoryEdit.titleCreate": "Записать элемент памяти",
  "knowledge.memoryEdit.titleEdit": "Редактировать {entry}",
  "knowledge.memoryEdit.scope": "Область",
  "knowledge.memoryEdit.scopeId": "ID области",
  "knowledge.memoryEdit.key": "Ключ",
  "knowledge.memoryEdit.value": "Значение (JSON — строки берутся в кавычки)",
  "knowledge.memoryEdit.embed": "Построить эмбеддинг значения (через настроенный эмбеддер; может стоить денег)",
  "knowledge.memoryEdit.valuePlaceholder": "\"Все агенты должны соблюдать лимиты запросов.\"  или  {json}",
  "knowledge.memoryEdit.ttl": "TTL (секунды; пусто — без срока действия)",
  "knowledge.memoryEdit.badJson": "Значение должно быть корректным JSON. {error}",
  "knowledge.memoryEdit.embedFailed": "Сохранено, но эмбеддинг не удался: {warning}",
  "knowledge.memoryEdit.cancel": "Отмена",
  "knowledge.memoryEdit.save": "Сохранить",
  "knowledge.memoryEdit.saving": "Сохранение…",

  "knowledge.assistant.missing":
    "Ассистенту документов нужен агент {agent}. Включите пакет {bundle} (см. его README) и перезагрузите страницу.",
  "knowledge.assistant.checking": "Проверка ассистента…",
  "knowledge.assistant.placeholder": "Попросите ассистента перестроить, импортировать, связать или упорядочить этот документ…",
  "knowledge.assistant.send": "отправить",
  "knowledge.assistant.failed": "запуск ассистента завершился ошибкой",

  "knowledge.chunkTree.empty": "Фрагментов нет.",
  "knowledge.chunkTree.untitled": "(без названия)",
  "knowledge.chunkTree.collapse": "свернуть",
  "knowledge.chunkTree.expand": "развернуть",

  "knowledge.subjectMerge.summary": "Объединить этот субъект с другим…",
  "knowledge.subjectMerge.help":
    "Когда этот субъект и другой обозначают одну и ту же сущность, объедините этот с тем, который остается. Его факты переходят туда, его утверждения перенаправляются туда (оригиналы сохраняются как недействительные), а этот документ остается архивированным указателем на оставшийся субъект.",
  "knowledge.subjectMerge.placeholder": "Остающийся: ID документа или естественный ключ (person:ada-lovelace)",
  "knowledge.subjectMerge.merge": "Объединить",
  "knowledge.subjectMerge.merging": "Объединение…",
  "knowledge.subjectMerge.confirm":
    "Объединить этот субъект с {target}? Его факты и утверждения перейдут к тому субъекту; этот останется архивированным указателем.",
  "knowledge.subjectMerge.notAnnounced": "Не объявлено: {reason}",
  "knowledge.subjectMerge.result.merged": "{duplicate} объединен с {survivor}",
  "knowledge.subjectMerge.result.facts": {
    one: "перенесен {count} факт",
    few: "перенесено {count} факта",
    many: "перенесено {count} фактов",
    other: "перенесено {count} факта",
  },
  "knowledge.subjectMerge.result.repointed": {
    one: "перенаправлено {count} утверждение",
    few: "перенаправлено {count} утверждения",
    many: "перенаправлено {count} утверждений",
    other: "перенаправлено {count} утверждения",
  },
  "knowledge.subjectMerge.result.retired": {
    one: "{count} архивировано",
    few: "{count} архивировано",
    many: "{count} архивировано",
    other: "{count} архивировано",
  },
  "knowledge.subjectMerge.result.left": {
    one: "{count} оставлено агенту связей",
    few: "{count} оставлено агенту связей",
    many: "{count} оставлено агенту связей",
    other: "{count} оставлено агенту связей",
  },

  "knowledge.subjectPrincipal.boundTo": "Привязан к пользователю {user}",
  "knowledge.subjectPrincipal.clear": "Сбросить привязку",
  "knowledge.subjectPrincipal.clearing": "Сброс…",
  "knowledge.subjectPrincipal.summary": "Привязать к пользователю…",
  "knowledge.subjectPrincipal.help":
    "Записывает, каким пользователем тенанта является этот субъект. Удаление данных этого пользователя тогда сообщает об этом субъекте, сбрасывает привязку и объявляет это; сам субъект и то, что тенант о нем знает, сохраняются.",
  "knowledge.subjectPrincipal.placeholder": "Пользователь: ID субъекта (u-ada)",
  "knowledge.subjectPrincipal.bind": "Привязать",
  "knowledge.subjectPrincipal.binding": "Привязка…",
  "knowledge.subjectPrincipal.confirmClear":
    "Сбросить привязку этого субъекта к {user}? Удаление данных этого пользователя больше не найдет этот субъект.",

  "knowledge.deleted.title": "Недавно удаленные",
  "knowledge.deleted.back": "К документам",
  "knowledge.deleted.link": "Недавно удаленные",
  "knowledge.deleted.help":
    "Удаленный документ или раздел хранится здесь {days} дн., и его можно восстановить; затем он удаляется окончательно. До тех пор он занимает {held} места этой области.",
  "knowledge.deleted.helpLoading": "То, что удаления в этой области еще хранят до окончательного удаления.",
  "knowledge.deleted.scope": "Область",
  "knowledge.deleted.scopeUser": "Мои документы",
  "knowledge.deleted.scopeTenant": "Документы арендатора",
  "knowledge.deleted.empty": "Здесь нет удаленного.",
  "knowledge.deleted.colWhat": "Удалено",
  "knowledge.deleted.colDeleted": "Когда и кем",
  "knowledge.deleted.colLeft": "Будет удалено через",
  "knowledge.deleted.colHeld": "Занимает",
  "knowledge.deleted.chunkOf": "Раздел документа {document}",
  "knowledge.deleted.daysLeft": {
    one: "{count} день",
    few: "{count} дня",
    many: "{count} дней",
    other: "{count} дня",
  },
  "knowledge.deleted.chunks": {
    one: "{count} раздел",
    few: "{count} раздела",
    many: "{count} разделов",
    other: "{count} раздела",
  },
  "knowledge.deleted.restore": "Восстановить",
  "knowledge.deleted.underNewPath": "Восстановить под новым именем…",
  "knowledge.deleted.restoreAs": "Восстановить сюда",
  "knowledge.deleted.newPathPlaceholder": "/новый/путь",
  "knowledge.deleted.truncated": "Удалений больше, чем показано; сначала идут самые новые.",
};
