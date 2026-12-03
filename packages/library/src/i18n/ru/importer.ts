// Russian for the importer section; keys and placeholders match ../en/importer.ts.
export const importer = {
  "import.title": "Импорт навыка / MCP-сервера из Claude Code",
  "import.source.hint": "Вставьте или загрузите {skill} или {mcp} / {dotMcp}. Все импортируется в хранилище {tenant}.",
  "import.source.tenant": "вашего тенанта",
  "import.source.upload": "загрузить файл",
  "import.source.paste": "…или вставьте содержимое",
  "import.source.placeholder": "---\nname: my-skill\ndescription: …\nallowed-tools: [WebFetch]\n---\n# Инструкции…",
  "import.source.type": "тип",
  "import.source.auto": "определить автоматически",
  "import.source.skill": "навык",
  "import.source.mcp": "конфигурация MCP",
  "import.source.unknownKind": "Не удалось определить, SKILL.md это или mcp.json — выберите тип ниже.",
  "import.cancel": "Отмена",
  "import.previewButton": "Просмотреть →",
  "import.preview.hint":
    "Будет импортировано {importable} из {total}. Измените имя, чтобы избежать конфликта; заблокированные строки пропускаются.",
  "import.action.create": "создать",
  "import.action.fork": "форк",
  "import.action.blocked": "заблокировано",
  "import.back": "← Назад",
  "import.commit": "Импортировать {count} →",
  "import.local.mcpWarning":
    "Локальные модели хорошо выполняют навыки, но небольшие локальные модели могут {ignore} — используйте модель с поддержкой инструментов ({medium} / {coder}) или облачную модель.",
  "import.local.ignore": "молча игнорировать вызовы инструментов MCP",
  "import.local.skillsOnly": "Навыки работают на любой локальной модели.",
  "import.useLocal": "Использовать с локальной LLM →",
  "import.done": "Готово",

  "import.parse.badYaml": "frontmatter не является корректным YAML: {detail}",
  "import.parse.noName": "у навыка нет пригодного имени — добавьте поле `name:` во frontmatter или задайте имя ниже.",
  "import.parse.sanitized": "имя нормализовано: «{from}» → «{to}»",
  "import.parse.emptyBody": "у навыка «{name}» пустое тело — субстрат не принимает пустые навыки.",
  "import.parse.largeBody": "тело большое (>100 КБ) — может превысить лимит тела навыка 128 КиБ.",
  "import.parse.badJson": "некорректный JSON: {detail}",
  "import.parse.notObject": "ожидался JSON-объект MCP-серверов",
  "import.parse.registries":
    "блок `registries` проигнорирован — у loomcycle нет интерфейса удаленных реестров (удобно для изолированных сетей).",
  "import.parse.noServers": "MCP-серверы не найдены (ожидался объект «mcpServers» или простая карта имя→сервер)",
  "import.parse.serverNotObject": "сервер «{name}»: пропущен (не объект)",
  "import.parse.serverNoName": "сервер «{name}»: пропущен (в имени нет допустимых символов)",
  "import.parse.stdioNoCommand": "сервер «{name}»: у stdio-сервера нет команды — пропущен.",
  "import.parse.httpNoUrl": "сервер «{name}»: у http-сервера нет URL — пропущен.",
  "import.parse.noImportable": "не найдено MCP-серверов, которые можно импортировать.",

  "import.check.stdioOff":
    "импорт stdio отключен. Задайте LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO=1 (RCE на хосте — включает оператор) или объявите сервер в yaml mcp_servers:.",
  "import.check.stdioRce": "⚠ stdio выполняет произвольную команду на хосте loomcycle (доверие уровня RCE).",
  "import.check.noAllowlist":
    "список разрешенных http-хостов не настроен — сервер вернет 422, пока оператор не добавит хост.",
  "import.check.hostEnv":
    "нужны переменные окружения хоста: {vars} — тенант не может их задать; попросите оператора их настроить (хранится ссылка, а не значение).",
  "import.check.skillInYaml": "навык с таким именем определен в yaml — импорт создает форк версии тенанта поверх него.",
  "import.check.activeExists": "активная версия уже существует — импорт добавляет новую версию (форк).",
  "import.check.reclaims": "существует архивированная версия с таким именем — импорт возвращает имя в использование (новая версия).",
  "import.check.serverOverride": "сервер с таким именем определен в yaml — импорт создает переопределение для тенанта.",
  "import.check.serverInYaml": "сервер с таким именем определен в yaml — импорт создает форк версии поверх него.",
};
