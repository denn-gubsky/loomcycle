// Ukrainian for the importer section; keys and placeholders match ../en/importer.ts.
export const importer = {
  "import.title": "Імпорт навички / MCP-сервера з Claude Code",
  "import.source.hint": "Вставте або надішліть {skill} чи {mcp} / {dotMcp}. Усе імпортується до сховища {tenant}.",
  "import.source.tenant": "вашого тенанта",
  "import.source.upload": "надіслати файл",
  "import.source.paste": "…або вставте вміст",
  "import.source.placeholder": "---\nname: my-skill\ndescription: …\nallowed-tools: [WebFetch]\n---\n# Інструкції…",
  "import.source.type": "тип",
  "import.source.auto": "визначити автоматично",
  "import.source.skill": "навичка",
  "import.source.mcp": "конфігурація MCP",
  "import.source.unknownKind": "Не вдалося визначити, чи це SKILL.md, чи mcp.json — виберіть тип нижче.",
  "import.cancel": "Скасувати",
  "import.previewButton": "Переглянути →",
  "import.preview.hint":
    "Буде імпортовано {importable} з {total}. Змініть назву, щоб уникнути конфлікту; заблоковані рядки пропускаються.",
  "import.action.create": "створити",
  "import.action.fork": "форк",
  "import.action.blocked": "заблоковано",
  "import.back": "← Назад",
  "import.commit": "Імпортувати {count} →",
  "import.local.mcpWarning":
    "Локальні моделі добре виконують навички, але малі локальні моделі можуть {ignore} — використовуйте модель із підтримкою інструментів ({medium} / {coder}) або хмарну модель.",
  "import.local.ignore": "мовчки ігнорувати виклики інструментів MCP",
  "import.local.skillsOnly": "Навички працюють на будь-якій локальній моделі.",
  "import.useLocal": "Використати з локальною LLM →",
  "import.done": "Готово",

  "import.parse.badYaml": "frontmatter не є коректним YAML: {detail}",
  "import.parse.noName": "навичка не має придатної назви — додайте поле `name:` у frontmatter або задайте назву нижче.",
  "import.parse.sanitized": "назву нормалізовано: «{from}» → «{to}»",
  "import.parse.emptyBody": "навичка «{name}» має порожнє тіло — субстрат не приймає порожніх навичок.",
  "import.parse.largeBody": "тіло велике (>100 КБ) — може перевищити ліміт тіла навички 128 КіБ.",
  "import.parse.badJson": "некоректний JSON: {detail}",
  "import.parse.notObject": "очікувався JSON-об’єкт MCP-серверів",
  "import.parse.registries":
    "блок `registries` проігноровано — loomcycle не має інтерфейсу віддалених реєстрів (зручно для ізольованих мереж).",
  "import.parse.noServers": "MCP-серверів не знайдено (очікувався об’єкт «mcpServers» або проста мапа назва→сервер)",
  "import.parse.serverNotObject": "сервер «{name}»: пропущено (не об’єкт)",
  "import.parse.serverNoName": "сервер «{name}»: пропущено (назва не містить придатних символів)",
  "import.parse.stdioNoCommand": "сервер «{name}»: stdio-сервер не має команди — пропущено.",
  "import.parse.httpNoUrl": "сервер «{name}»: http-сервер не має URL — пропущено.",
  "import.parse.noImportable": "не знайдено MCP-серверів, які можна імпортувати.",

  "import.check.stdioOff":
    "імпорт stdio вимкнено. Задайте LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO=1 (RCE на хості — вмикає оператор) або оголосіть сервер у yaml mcp_servers:.",
  "import.check.stdioRce": "⚠ stdio виконує довільну команду на хості loomcycle (довіра рівня RCE).",
  "import.check.noAllowlist":
    "список дозволених http-хостів не налаштовано — сервер поверне 422, доки оператор не додасть хост.",
  "import.check.hostEnv":
    "потрібні змінні середовища хоста: {vars} — тенант не може їх задати; попросіть оператора їх налаштувати (зберігається посилання, а не значення).",
  "import.check.skillInYaml": "навичку з такою назвою визначено в yaml — імпорт створює форк версії тенанта поверх неї.",
  "import.check.activeExists": "активна версія вже існує — імпорт додає нову версію (форк).",
  "import.check.reclaims": "існує архівована версія з такою назвою — імпорт повертає назву у використання (нова версія).",
  "import.check.serverOverride": "сервер із такою назвою визначено в yaml — імпорт створює перевизначення для тенанта.",
  "import.check.serverInYaml": "сервер із такою назвою визначено в yaml — імпорт створює форк версії поверх нього.",
};
