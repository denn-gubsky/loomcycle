import type { Translations } from "@loomcycle/i18n/catalog";
import type { knowledgeDocuments as en } from "../../en/knowledge/documents";

// Ukrainian for ../../en/knowledge/documents.ts. Terms follow the confirmed
// glossary, /loomcycle/docs/i18n-glossary in the loomcycle store. "Purge" (a
// volume's directory tree deleted with it) is «Стерти», kept apart from
// "Delete" (unmap only), «Видалити».
export const knowledgeDocuments: Translations<typeof en> = {
  "knowledge.paths.loadingStars": "Завантаження зоряної карти…",
  "knowledge.documents.noId": "В URL немає ідентифікатора документа.",

  // UserProfileEntry.
  "knowledge.profile.open": "Профіль користувача",
  "knowledge.profile.help": "Що ваші агенти знають про цього користувача. До збереження нічого не записується; потім профіль редагується за розділами, як будь-який документ.",
  "knowledge.profile.text": "Текст профілю (Markdown)",
  "knowledge.profile.savedElsewhere": "Тим часом профіль уже було збережено, тому ваш не записано. Скопіюйте свій текст, перш ніж закрити це вікно.",
  "knowledge.profile.openSaved": "Відкрити збережений профіль",
  "knowledge.profile.cancel": "Скасувати",
  "knowledge.profile.save": "Зберегти",
  "knowledge.profile.saving": "Збереження…",

  "knowledge.volumes.title": "Томи",
  "knowledge.volumes.loadFailed": "Не вдалося завантажити томи: {error}",
  "knowledge.volumes.deleteFailed": "Не вдалося видалити: {error}",
  "knowledge.volumes.purgeFailed": "Не вдалося стерти: {error}",
  "knowledge.volumes.deleteConfirm":
    "Видалити (від’єднати) том «{name}»? Це прибирає зіставлення, але ЗАЛИШАЄ файли на диску. Щоб видалити й дерево каталогів, скористайтеся «Стерти».",
  "knowledge.volumes.count": {
    one: "{count} том",
    few: "{count} томи",
    many: "{count} томів",
    other: "{count} тома",
  },
  "knowledge.volumes.reload": "Оновити томи",
  "knowledge.volumes.new": "+ Створити",
  "knowledge.volumes.newTitle": "Створити динамічний том для цього тенанта",
  "knowledge.volumes.newVolume": "+ Новий том",
  "knowledge.volumes.listLabel": "список томів",
  "knowledge.volumes.filterPlaceholder": "фільтр за назвою або шляхом…",
  "knowledge.volumes.filterLabel": "Фільтрувати томи за назвою або шляхом",
  "knowledge.volumes.treeLabel": "Томи",
  "knowledge.volumes.noMatch": "за фільтром нічого не знайдено",
  "knowledge.volumes.sectionCount": {
    one: "{count} том ({section})",
    few: "{count} томи ({section})",
    many: "{count} томів ({section})",
    other: "{count} тома ({section})",
  },
  "knowledge.volumes.section.static.label": "статичні",
  "knowledge.volumes.section.static.about":
    "yaml оператора: спільна основа підключень, яку бачить кожен тенант. Тут лише для читання; змініть yaml і перезапустіть.",
  "knowledge.volumes.section.dynamic.label": "динамічні",
  "knowledge.volumes.section.dynamic.about":
    "Власні томи цього тенанта, створені всередині динамічного кореня. «Видалити» від’єднує том (файли залишаються); «Стерти» видаляє дерево каталогів.",
  "knowledge.volumes.section.ephemeral.label": "тимчасові",
  "knowledge.volumes.section.ephemeral.about":
    "Живі томи в межах запуску: створюються під час запуску, успадковуються субагентами, стираються, коли запуск завершується. Тут лише для читання.",
  "knowledge.volumes.sectionLead": "{section}: ",
  "knowledge.volumes.boundByHelp":
    "«Підключають» перелічує агентів зі статичної конфігурації, які підключають том; агент, створений під час роботи, може підключити том, не з’явившись тут.",
  "knowledge.volumes.empty.ephemeral": "Живих тимчасових томів немає. Вони з’являються тут, поки активний запуск, що їх створив.",
  "knowledge.volumes.empty.static": "У yaml loomcycle немає статичних томів.",
  "knowledge.volumes.empty.dynamic": "Динамічних томів ще немає. Створіть перший тут.",

  "knowledge.volumes.mark.default": "типовий",
  "knowledge.volumes.mark.dynamicRoot": "динамічний корінь",
  "knowledge.volumes.mark.run": "запуск {run}",
  "knowledge.volumes.boundByAgents": {
    one: "підключає {count} агент",
    few: "підключають {count} агенти",
    many: "підключають {count} агентів",
    other: "підключають {count} агента",
  },
  "knowledge.volumes.boundByAgentsLabel": {
    one: "підключає {count} агент",
    few: "підключають {count} агенти",
    many: "підключають {count} агентів",
    other: "підключають {count} агента",
  },
  "knowledge.volumes.delete": "Видалити",
  "knowledge.volumes.deleteTitle": "Від’єднати том: прибирає зіставлення, файли на диску залишаються",
  "knowledge.volumes.purgeAction": "Стерти…",
  "knowledge.volumes.purgeTitle": "Незворотно: прибирає зіставлення І видаляє дерево каталогів",
  "knowledge.volumes.field.source": "джерело",
  "knowledge.volumes.field.path": "шлях",
  "knowledge.volumes.field.mode": "режим",
  "knowledge.volumes.field.default": "типовий",
  "knowledge.volumes.field.dynamicRoot": "динамічний корінь",
  "knowledge.volumes.field.run": "запуск",
  "knowledge.volumes.field.created": "створено",
  "knowledge.volumes.yes": "так",
  "knowledge.volumes.dynamicRootYes": "так — динамічні томи створюються всередині нього",
  "knowledge.volumes.boundBy": "підключають",
  "knowledge.volumes.noBinding": "Жоден агент зі статичної конфігурації його не підключає.",
  "knowledge.volumes.staticOnly":
    "Лише агенти зі статичної конфігурації: агент, створений під час роботи, може підключити цей том, не з’явившись тут.",
  "knowledge.volumes.staticOnlyPurge":
    "Лише агенти зі статичної конфігурації: агент, створений під час роботи, може підключити цей том, не з’явившись тут, тож перевірте перед стиранням.",

  "knowledge.volumes.purge.title": "Стерти том · {name}",
  "knowledge.volumes.purge.warning":
    "Ця дія {destructive}. «Стерти» прибирає зіставлення І рекурсивно видаляє дерево каталогів{path} на диску. Скасувати це неможливо. Щоб від’єднати том без видалення файлів, скористайтеся «Видалити». {stillUsed} — цей стовпець показує лише агентів зі статичної конфігурації.",
  "knowledge.volumes.purge.destructive": "незворотна",
  "knowledge.volumes.purge.stillUsed":
    "Агент, створений під час роботи, може досі використовувати цей том, навіть якщо в «Підключають» нікого немає",
  "knowledge.volumes.purge.typeName": "Введіть назву тому {name} для підтвердження",
  "knowledge.volumes.purge.cancel": "Скасувати",
  "knowledge.volumes.purge.submit": "Стерти",
  "knowledge.volumes.purge.submitting": "Стирання…",

  "knowledge.volumeEdit.title": "Створити том",
  "knowledge.volumeEdit.name": "Назва",
  "knowledge.volumeEdit.nameHint":
    "Лише малі латинські літери, цифри, {underscore} і {dash} (1–64 символи, без крапки чи скісної риски на початку).",
  "knowledge.volumeEdit.nameTaken":
    "Том із назвою {name} уже існує — виберіть іншу назву (назви зі статичного yaml та наявних динамічних томів зайняті).",
  "knowledge.volumeEdit.mode": "Режим",
  "knowledge.volumeEdit.modeRw": "rw — читання і запис (Write/Edit дозволено)",
  "knowledge.volumeEdit.modeRo": "ro — лише читання (Write/Edit заборонено)",
  "knowledge.volumeEdit.pathHint":
    "Шлях визначає середовище виконання всередині динамічного кореня, дозволеного оператором, — ви вибираєте лише назву й режим.",
  "knowledge.volumeEdit.noRoot":
    "Динамічний корінь томів не налаштовано — оператор має позначити статичний том `dynamic_root: true` у yaml loomcycle, перш ніж можна буде створювати динамічні томи.",
  "knowledge.volumeEdit.cancel": "Скасувати",
  "knowledge.volumeEdit.create": "Створити",
  "knowledge.volumeEdit.creating": "Створення…",

  "knowledge.memoryEdit.titleCreate": "Записати елемент пам’яті",
  "knowledge.memoryEdit.titleEdit": "Редагувати {entry}",
  "knowledge.memoryEdit.scope": "Область",
  "knowledge.memoryEdit.scopeId": "ID області",
  "knowledge.memoryEdit.key": "Ключ",
  "knowledge.memoryEdit.value": "Значення (JSON — рядки беруться в лапки)",
  "knowledge.memoryEdit.embed": "Створити ембединг значення (через налаштований ембедер; може коштувати грошей)",
  "knowledge.memoryEdit.valuePlaceholder": "\"Усі агенти мають дотримуватися лімітів запитів.\"  або  {json}",
  "knowledge.memoryEdit.ttl": "TTL (секунди; порожньо — без строку дії)",
  "knowledge.memoryEdit.badJson": "Значення має бути коректним JSON. {error}",
  "knowledge.memoryEdit.embedFailed": "Збережено, але ембединг не вдався: {warning}",
  "knowledge.memoryEdit.cancel": "Скасувати",
  "knowledge.memoryEdit.save": "Зберегти",
  "knowledge.memoryEdit.saving": "Збереження…",

  "knowledge.assistant.missing":
    "Асистентові документів потрібен агент {agent}. Увімкніть пакет {bundle} (див. його README) і перезавантажте сторінку.",
  "knowledge.assistant.checking": "Перевірка асистента…",
  "knowledge.assistant.placeholder": "Попросіть асистента перебудувати, імпортувати, пов’язати або впорядкувати цей документ…",
  "knowledge.assistant.send": "надіслати",
  "knowledge.assistant.failed": "запуск асистента завершився помилкою",

  "knowledge.chunkTree.empty": "Фрагментів немає.",
  "knowledge.chunkTree.untitled": "(без назви)",
  "knowledge.chunkTree.collapse": "згорнути",
  "knowledge.chunkTree.expand": "розгорнути",

  "knowledge.subjectMerge.summary": "Об’єднати цей суб’єкт з іншим…",
  "knowledge.subjectMerge.help":
    "Коли цей суб’єкт та інший означають ту саму сутність, об’єднайте цей із тим, що залишається. Його факти переходять туди, його твердження перенаправляються туди (оригінали зберігаються як недійсні), а цей документ залишається архівованим вказівником на суб’єкт, що залишився.",
  "knowledge.subjectMerge.placeholder": "Той, що залишається: ID документа або природний ключ (person:ada-lovelace)",
  "knowledge.subjectMerge.merge": "Об’єднати",
  "knowledge.subjectMerge.merging": "Об’єднання…",
  "knowledge.subjectMerge.confirm":
    "Об’єднати цей суб’єкт із {target}? Його факти й твердження перейдуть до того суб’єкта; цей залишиться архівованим вказівником.",
  "knowledge.subjectMerge.notAnnounced": "Не оголошено: {reason}",
  "knowledge.subjectMerge.result.merged": "{duplicate} об’єднано з {survivor}",
  "knowledge.subjectMerge.result.facts": {
    one: "перенесено {count} факт",
    few: "перенесено {count} факти",
    many: "перенесено {count} фактів",
    other: "перенесено {count} факту",
  },
  "knowledge.subjectMerge.result.repointed": {
    one: "перенаправлено {count} твердження",
    few: "перенаправлено {count} твердження",
    many: "перенаправлено {count} тверджень",
    other: "перенаправлено {count} твердження",
  },
  "knowledge.subjectMerge.result.retired": {
    one: "{count} архівовано",
    few: "{count} архівовано",
    many: "{count} архівовано",
    other: "{count} архівовано",
  },
  "knowledge.subjectMerge.result.left": {
    one: "{count} залишено агентові зв’язків",
    few: "{count} залишено агентові зв’язків",
    many: "{count} залишено агентові зв’язків",
    other: "{count} залишено агентові зв’язків",
  },

  "knowledge.subjectPrincipal.boundTo": "Прив’язано до користувача {user}",
  "knowledge.subjectPrincipal.clear": "Скинути прив’язку",
  "knowledge.subjectPrincipal.clearing": "Скидання…",
  "knowledge.subjectPrincipal.summary": "Прив’язати до користувача…",
  "knowledge.subjectPrincipal.help":
    "Записує, яким користувачем тенанта є цей суб’єкт. Видалення даних цього користувача тоді повідомляє про цей суб’єкт, скидає прив’язку й оголошує це; сам суб’єкт і те, що тенант про нього знає, зберігаються.",
  "knowledge.subjectPrincipal.placeholder": "Користувач: ID суб’єкта (u-ada)",
  "knowledge.subjectPrincipal.bind": "Прив’язати",
  "knowledge.subjectPrincipal.binding": "Прив’язування…",
  "knowledge.subjectPrincipal.confirmClear":
    "Скинути прив’язку цього суб’єкта до {user}? Видалення даних цього користувача більше не знайде цей суб’єкт.",

  "knowledge.deleted.title": "Нещодавно видалені",
  "knowledge.deleted.back": "До документів",
  "knowledge.deleted.link": "Нещодавно видалені",
  "knowledge.deleted.help":
    "Видалений документ чи розділ зберігається тут {days} дн., і його можна відновити; потім його буде видалено остаточно. Доти він займає {held} місця цієї області.",
  "knowledge.deleted.helpLoading": "Те, що видалення в цій області ще зберігають до остаточного видалення.",
  "knowledge.deleted.scope": "Область",
  "knowledge.deleted.scopeUser": "Мої документи",
  "knowledge.deleted.scopeTenant": "Документи орендаря",
  "knowledge.deleted.empty": "Тут немає видаленого.",
  "knowledge.deleted.colWhat": "Видалено",
  "knowledge.deleted.colDeleted": "Коли і ким",
  "knowledge.deleted.colLeft": "Буде видалено через",
  "knowledge.deleted.colHeld": "Займає",
  "knowledge.deleted.chunkOf": "Розділ документа {document}",
  "knowledge.deleted.daysLeft": {
    one: "{count} день",
    few: "{count} дні",
    many: "{count} днів",
    other: "{count} дня",
  },
  "knowledge.deleted.chunks": {
    one: "{count} розділ",
    few: "{count} розділи",
    many: "{count} розділів",
    other: "{count} розділу",
  },
  "knowledge.deleted.restore": "Відновити",
  "knowledge.deleted.underNewPath": "Відновити під новою назвою…",
  "knowledge.deleted.restoreAs": "Відновити сюди",
  "knowledge.deleted.newPathPlaceholder": "/новий/шлях",
  "knowledge.deleted.truncated": "Видалень більше, ніж показано; спершу йдуть найновіші.",
};
