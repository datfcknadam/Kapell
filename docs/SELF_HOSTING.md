# R15. Повседневная разработка и самообновление

## Стабильная сборка

Выполняйте из обычного терминала. Нужен Go 1.26 или новее в PATH, с уже доступными модулями. Укажите чистый существующий checkout Kapell с R15. Подойдёт отдельный Git worktree от проверенного коммита. В нём должны отсутствовать незакоммиченные и игнорируемые файлы.

```bash
SOURCE=$(pwd -P)
STATE="$HOME/.kapell-r15"
mkdir -p "$STATE"
go build -o "$STATE/bootstrap" ./cmd/orchestrator
"$STATE/bootstrap" --state-dir "$STATE" self build --repo "$SOURCE"
"$STATE/bootstrap" --state-dir "$STATE" self validate
"$STATE/bootstrap" --state-dir "$STATE" self status
```

Просмотрите результат `validate`. Для установки вручную передайте SHA-256, показанный в `candidate.sha256`.

```bash
"$STATE/bootstrap" --state-dir "$STATE" self promote <validated-sha256>
KAPELL="$STATE/self/current/kapell"
"$KAPELL" --state-dir "$STATE" self status
```

При продвижении Kapell атомарно переключает ссылку `current`. Исполняемые файлы хранятся по SHA-256. Уже запущенные процессы продолжают работать со своим экземпляром. Для отката передайте `active.previous_sha256` из `self status`.

```bash
"$KAPELL" --state-dir "$STATE" self rollback <previous-sha256>
```

Если стабильный запуск недоступен, выполните ту же команду через `"$STATE/bootstrap"`. После первого продвижения предыдущая версия появляется при следующем успешном продвижении. `operation.lock` исключает параллельные операции с одним каталогом сборок. После аварийного завершения удаляйте этот пустой каталог только после проверки, что операции `self` завершились.

## Работа в проекте

```bash
"$KAPELL" --state-dir "$STATE" tui --repo /path/to/project
"$KAPELL" --state-dir "$STATE" tui <task-id>
```

Для вопросов по репозиторию и реализации проект должен иметь существующий Git-коммит. Kapell показывает задачи выбранного проекта и создаёт для каждой Git worktree от исходного HEAD.

- `/ask <вопрос>` открывает новый вопрос по коду. `/new <запрос>` начинает новую задачу.
- `/send <запрос>` продолжает выбранную завершённую автоматическую задачу. `/model codex|chatgpt <slug|auto>` задаёт модель для новой задачи или следующего запроса.
- `diff`, `next` и `prev` показывают изменённые пути и страницы отфильтрованного diff. Полный результат доступен в выведенном worktree. `/accept` фиксирует принятие просмотренного снимка, `/reject` фиксирует отклонение. Оба действия сохраняют worktree для пользователя. Слияние выполняется вручную.
- `/cancel` отменяет задачу. Выход через `q` прерывает локальный запуск. `/resume` возобновляет незавершённую задачу; при неопределённом исходе записи сначала проверьте worktree, затем выполните `/resume accept` для проверки текущих изменений или `/resume retry` для повторного этапа. Если за время паузы истёк бюджет, измените его явно через `resume --resources`.
- `tests`, `usage` и `events` показывают ход задачи. В заголовке видны режим, этап, модель, effort, транспорт, причины маршрута и эскалации, наблюдаемые токены и доступная квота. Квота берётся из снимков провайдера.

CLI-эквивалент для ревью:

```bash
"$KAPELL" --state-dir "$STATE" review diff "$TASK"
"$KAPELL" --state-dir "$STATE" review accept "$TASK" <fingerprint>
# Или review reject "$TASK"
"$KAPELL" --state-dir "$STATE" inspect "$TASK"
```

В SQLite сохраняются тип, маршруты запросов, попытки с моделью и effort, этапы, итоговое число изменённых файлов и время, локальные проверки, наблюдаемые токены, ремонты и решение пользователя. `inspect` показывает их вместе. Итоговое время считается от первого запуска до окончания, включая паузы. Записи подходят для последующей сверки по задачам. R15 использует прежние правила маршрутизации.

## Первая задача Kapell

В CLI нет регрессионного теста на запрет изменений в fast. Добавьте `TestAutoFastRejectsCodeEdits` в `cmd/orchestrator/auto_test.go`. Тест выполняет `auto --mode fast "Fix a typo in README.md"` с изолированным каталогом состояния, ожидает `fast mode cannot modify files` и подтверждает пустой список задач. Фикстура провайдера для этой проверки не требуется. Изменять рабочий код для выполнения этой задачи не требуется.

Подготовьте отдельную конфигурацию за пределами исходников и worktree задачи:

```bash
cat > "$STATE/r15-first.yaml" <<'YAML'
execution_mode: direct
context_bytes: 16000
checks: [[go, test, ./...]]
routing:
  policy: economy
  allow_premium_models: false
  allow_premium_fallback: false
  excluded_model_patterns: ["*astra*"]
resources:
  max_turns: 1
  max_repairs: 0
  max_effort: low
  max_seconds: 900
  allowed_models: [gpt-6-sol]
  allowed_transports: [app-server]
providers:
  codex: {kind: codex, transport: app-server}
workflow:
  - {role: implementer, provider: codex}
  - {role: tester, provider: local}
YAML

"$KAPELL" --state-dir "$STATE" --config "$STATE/r15-first.yaml" auto --prepare \
  --repo "$SOURCE" --mode direct --codex-model gpt-6-sol \
  'Add only cmd/orchestrator/auto_test.go with TestAutoFastRejectsCodeEdits. Execute the Cobra command auto --mode fast "Fix a typo in README.md" using a temporary state directory. Assert fast mode cannot modify files and assert the stored task list is empty. Do not edit production code.'
```

`--prepare` сохраняет план и ID без обращений к провайдеру. Запишите ID в `TASK`. Следующая команда разрешает один живой turn Codex и использует сохранённый план. При недоступной модели задача остановится.

```bash
"$KAPELL" --state-dir "$STATE" resume "$TASK"
```

После просмотра и принятия diff выполните команды ниже. Успех требует изменения ровно одного заявленного файла и прохождения нового теста вместе с остальным набором. Вывод локальных тестов доступен в терминале, их итог привязан к задаче в SQLite.

```bash
"$KAPELL" --state-dir "$STATE" self build --task "$TASK"
"$KAPELL" --state-dir "$STATE" self validate
"$KAPELL" --state-dir "$STATE" inspect "$TASK"
```

В собственном репозитории Kapell проверяет состав изменений на границах этапов. Агентские правки допускаются в TUI, Go-тестах командного пакета и Markdown в `docs/`. Попытки изменить другие пути, добавить игнорируемые файлы или заменить разрешённые файлы ссылками блокируют использование результата. Workflow запускает проверки исходников Git и gofmt. Команда `self validate` выполняет полный Go-набор и smoke кандидата после просмотра изменений человеком. Проверенный процесс работает с правами пользователя. Изменения политики, авторизации, sandbox и платного доступа требуют отдельного согласования и проверенного разработчиком коммита. Для такого релиза используется `self build --repo`.

## Аудит Provider

У общего интерфейса уже есть точки входа `Models`, `Run`, `Doctor`, `Quota` и `Capabilities`. Workflow получает адаптер через registry и использует общий контракт запросов, событий, usage и ошибок.

| Что описывается | Где находится сейчас | Что понадобится при расширении |
| --- | --- | --- |
| Модель | `domain.Model`, каталог, запрошенные и фактические model/effort | Описывать поддерживаемые effort, контекст и выход на уровне модели. |
| Транспорт | Конфигурация адаптера, `providerTransport`, ID сессии и события | Держать возобновление, отмену и события рядом с конкретным протоколом. Сейчас transport ID проверяется закрытым списком. |
| Авторизация | Сам адаптер, `Doctor` и provenance в `Response.Authorization` | Добавлять отдельные адаптеры авторизации с явной областью действия. Credentials остаются вне запросов модели. |
| Инструменты и доступ | `Capabilities.Filesystem/Commands/Write`, `Request.Write` | Проверять реальный способ ограничения записи, запуска команд и сети для каждого транспорта. |
| Квота и цена | `Quota` и `QuotaGroup`, usage и цены моделей, политика платного API | Раздельно сохранять окна и источник квоты, наблюдаемые токены, вид авторизации и оценки денежных затрат. `Paid/Tier` пока относятся к маршрутизации адаптера. |

Claude Code и OpenCode имеют существующие CLI-адаптеры с ограниченными возможностями. Ollama использует loopback HTTP. OpenAI-compatible использует потоковый Chat Completions с отдельным денежным бюджетом. Gemini CLI и Kimi могут подключаться через новый адаптер интерфейса с собственными каталогом, отменой, форматом событий и авторизацией. Сейчас автоматический workflow сознательно ограничен Codex и ChatGPT Plan. Для участия других адаптеров потребуется явная регистрация транспорта, политика маршрута и отдельная проверка возможностей. R15 сохраняет текущие интеграции.
