# Kapell

Локальный оркестратор coding-задач. Он выбирает исполнителя, передаёт ограниченный контекст, запускает проверки в отдельном Git worktree и сохраняет ход задачи в SQLite.

## Разработка

Актуальный код всех объединённых релизов находится в основном checkout `Kapell` на ветке `main`. Следующие этапы фиксируются последовательными коммитами. Старые релизные worktree и локальные кандидаты служат архивами, изоляция задач самого Kapell сохраняется.

Для просмотра истории выбора модели используйте `kapell route evidence <task-id>`. Через `/config` доступны `routing.adaptive`, `routing.adaptive_shadow` и `routing.adaptive_stages` (Adaptive repair routing). Теневой режим оценивает выбор первого прохода без смены модели. Адаптивная маршрутизация этапов учитывает результат локальной проверки, поддерживаемый effort и возможность повторно использовать контекст. В поставляемой конфигурации она включена. Для существующей конфигурации включите `routing.adaptive_stages: true`.

### Экономное выполнение

- `/decl <identifier> <Go file>` — поиск декларации в закреплённой ревизии без вызова модели.
- `/format-go <Go file>` — локальное превью gofmt.
- `Найди самый большой файл на компьютере` / `find the largest file on my computer` — автоматический Local-поиск обычного файла по метаданным доступных локальных дисков. Git-репозиторий и модель не требуются.
- `/native <objective>` или `kapell auto --single-pass "<objective>" --repo PATH` — один ответ Native и локальная проверка полученной правки. При недостаточном контексте или неуспешной проверке задача приостанавливается. Обычный Native доступен через `auto --mode native`.
- `kapell inspect <task-id>` — фактические обращения, модель, effort, причины маршрутизации, usage и проверки.

### Самооптимизация маршрутизации

- `kapell self optimize report` — локально найти сопоставимые улучшения по истории задач и оценить окупаемость одного запроса советчику.
- `kapell self optimize run --max-model-turns 1` — один явно разрешённый запрос модели, если есть достаточно измерений. Kapell проверяет выбор на более новых наблюдениях, скрытых от модели.
- `kapell self optimize run --max-model-turns 1 --apply` — тот же цикл с автоматической активацией прошедших проверку правил.
- `kapell self optimize apply <evidence-id>` — повторно проверить и активировать сохранённого кандидата локально.
- `kapell self optimize status` / `kapell self optimize rollback` — текущие правила и возврат предыдущего поколения без inference.

На macOS `kapell self optimize background start` запускает локальную проверку раз в час через пользовательский LaunchAgent. `--advisor-interval 24h` разрешает максимум один фоновый запрос за скользящие 24 часа с автоматическим применением проверенного решения. Состояние видно через `kapell self optimize background status`, расписание снимается через `kapell self optimize background stop`. `background tick` выполняет отдельную проверку и подходит для системного планировщика на других платформах.

При недостаточной выборке, малой ожидаемой экономии или повторной обработке той же выборки новый модельный запрос отсутствует. Явные модельные overrides, лимиты effort, каталог, бюджет и `adaptive_shadow` остаются обязательными для исполнения.


## Запуск

Нужны Go 1.26+, Git и репозиторий с коммитом. Для записи кода установите и авторизуйте Codex CLI. Ollama нужен только для локального текстового исполнения. ripgrep ускоряет построение списка файлов.

### Диагностика вне sandbox Codex

Из обычного терминала macOS в каталоге Kapell выполните:

```bash
./scripts/check-local.sh
./scripts/check-local.sh --live --probe-model gpt-6-sol
```

Первая команда проверяет запуск subprocess, Git worktree, SQLite, OAuth endpoint без credentials, локальный Ollama, вход Codex и оба CLI-интерфейса. HTTP-ответ `401` от API подтверждает доступность endpoint для запроса без credentials. Вторая команда делает реальный read-only turn через `codex exec --json`, проверяет старт и завершение turn, отменяет следующий и проверяет восстановление по сохранённому thread ID. Если `chatgpt_login` равен `false`, выполните `codex login` из того же терминала. Для проверки конкретных моделей используйте `--probe-model <id>` и при необходимости `--effort <уровень>`. [Сценарии бенчмарка и проверки восстановления](docs/BENCHMARKS.md)

### Проверка изменения кода

```bash
make build
python3 -B benchmarks/run.py --orchestrator bin/orchestrator --smoke both --quota
```

Сценарий создаёт временный Git-репозиторий с ошибкой в `Clamp`, запускает Kapell через `exec` и при успехе повторяет ту же задачу через `app-server`. Он проверяет изменение файла, финальный ответ, сохранённый thread ID и токены, результат `go test` и статус задачи после чтения из SQLite. Артефакты остаются в каталоге, который печатается перед запуском. [Замеры и команды](docs/BENCHMARKS.md)

По умолчанию используется `codex exec --json`. Для выбора альтернативы задайте `transport: app-server` у провайдера с `kind: codex` в YAML Kapell. Для записывающих ролей разрешена запись в worktree. У читающих ролей доступ к worktree только на чтение. На macOS оба транспорта используют штатный sandbox Codex. Он блокирует сеть для команд модели и ограничивает запись рабочим деревом. Штатный sandbox допускает чтение доступных пользователю путей за пределами рабочего дерева. На других системах Kapell использует именованный профиль с ограничениями на чтение чувствительных путей.


```bash
make build
bin/orchestrator init
bin/orchestrator providers doctor
bin/orchestrator run --repo /path/to/repo "Исправь обработку пустого списка"
```

В созданном `config.yaml` установите команды вашего проекта в `checks`, например `[go, test, ./...]`, `[npm, test]` или `[python3, -m, pytest]`. По умолчанию список пуст. Для правок нужны явно настроенные проверки. Команды задаются массивами аргументов и запускаются в отдельном worktree. Политика берётся из пользовательской конфигурации и сохраняется с задачей. Kapell создаёт worktree от зафиксированного HEAD, поэтому сначала закоммитьте исходный код, который должен быть виден агенту. Результат остаётся в worktree, путь печатается вместе с идентификатором задачи.

```bash
bin/orchestrator status
bin/orchestrator status <task-id> --watch
bin/orchestrator tui <task-id>
bin/orchestrator usage <task-id>
bin/orchestrator resume <task-id>
bin/orchestrator cancel <task-id>
bin/orchestrator models list
bin/orchestrator config
```

После неопределённого завершения записывающего этапа осмотрите worktree. `resume <task-id> --accept-interrupted` передаёт текущие изменения на дальнейшую проверку. `--retry-interrupted` разрешает повтор этапа и использует сохранённую сессию Codex, если она подходит выбранной модели. Для продолжения после лимита с неизвестным временем восстановления проверьте доступность и выполните `providers reset-quota chatgpt-plan`, затем `resume`.

Встроенная политика выбирает текстовый workflow для запросов из `read_only_kinds`. Для дополнительного текстового исполнения можно настроить `opencode` с установленным OpenCode V2 и локальным Ollama или `claude-code` с явным Anthropic API-ключом, бюджетом и настроенными ценами моделей.

## Ручной ChatGPT

В [примере ChatGPT → Codex → ChatGPT](configs/chatgpt-codex.yaml) этапы планирования и ревью ожидают ручной ответ. Используйте `--config configs/chatgpt-codex.yaml` при создании задачи. Для остальных команд достаточно идентификатора задачи и того же каталога состояния.

```bash
bin/orchestrator chatgpt prompt <task-id>
bin/orchestrator chatgpt reply <task-id> reply.txt
```

Вставьте запрос в обычный чат, сохраните его ответ и передайте файл. Последняя строка ревью должна быть `VERDICT: PASS` или `VERDICT: FAIL`. Команда импорта продолжает сохранённый workflow.

## Workflow и бюджет

Для параллельного планирования или ревью укажите одинаковый `parallel` у соседних этапов. Записанные этапы выполняются последовательно. `update-workflow <task-id> <workflow.yaml>` ставит изменение в очередь на ближайшую границу этапа. Файл содержит полный список `workflow`, включая уже начатые шаги. Для приостановленной задачи также доступен `resume --workflow`.

Платный API включается через `allow_paid: true` и положительный `task_budget_microusd`. Для провайдера `openai-compatible` задайте HTTPS `endpoint`, имя переменной окружения `key_env` и модели с `id`, `context_tokens`, `max_output_tokens`, `input_microusd_per_million` и `output_microusd_per_million`. Значение `1000000` в цене соответствует одному доллару за миллион токенов. Нужна поддержка потокового Chat Completions с ограничением `max_completion_tokens`. Оценка строится по заданным ценам. Для уже разрешённого платного режима бюджет задачи можно увеличить через `resume --budget-microusd`.

Запускайте проверки в доверенном репозитории. Политика Codex ограничивает рабочую область. Команды проверок запускаются локально с вашими правами. Покрытие и условия live-проверки описаны в [ограничениях](docs/LIMITATIONS.md).

## Разработка

```bash
make test
make vet
python3 benchmarks/run.py --orchestrator bin/orchestrator
```

[Исследование](docs/RESEARCH.md) · [Архитектура](docs/ARCHITECTURE.md) · [Прогресс](docs/PROGRESS.md) · [Бенчмарк](docs/BENCHMARKS.md)

## ChatGPT Plan через Sign in with ChatGPT

Из обычного терминала macOS в каталоге Kapell:

```bash
make kapell
bin/kapell auth login chatgpt
bin/kapell auth status
bin/kapell models list --provider chatgpt
bin/kapell ask 'Reply with exactly KAPELL_OK'
```

В браузере выберите аккаунт и рабочее пространство, затем разрешите использование плана. `ask` выбирает первую доступную модель из каталога аккаунта. Для конкретной модели передайте её slug через `--model`. Команда печатает результат и пишет ID задачи в stderr. Токены доступны через `bin/kapell usage <task-id>`, подробности попыток через `bin/kapell status <task-id>`.

Изоляция текста и работы с кодом:

- `ask` выполняет один прямой запрос без Git, shell, файловых инструментов и платного API.
- Для работы с репозиторием используйте `bin/kapell --config configs/chatgpt-plan-codex.yaml run --repo /path/to/repo 'Описание изменения'`. Укажите команды проверки целевого проекта в выбранном YAML.
- `bin/kapell providers doctor` проверяет доступность каталога. Один завершённый `ask` проверяет inference. Для ручного обмена доступен `configs/chatgpt-codex.yaml`.

`auth login chatgpt --consent` запрашивает разрешение заново, `--new` подключает другой аккаунт или workspace, а `--profile <id>` повторно авторизует существующий профиль. `auth logout chatgpt` отзывает обновляемую сессию и очищает локальные токены выбранного профиля. При пользовательском `--state-dir` используйте тот же каталог для всех команд и держите его за пределами репозитория.

После ошибки лимита Kapell приостанавливает профиль маршрута Responses. Проверьте состояние в [ChatGPT Usage](https://chatgpt.com/settings/usage). После подтверждения восстановления выполните `bin/kapell providers reset-quota chatgpt-plan-responses`.


## Политика выбора моделей

По умолчанию действует профиль `economy`. Для классификации и суммаризации он предпочитает GPT-5.6-Luna, для простого текста GPT-6-Luna. Планирование, ревью, сложная архитектура и сложные правки предпочитают GPT-6.2-Sol. Простые правки предпочитают GPT-6-Sol. Kapell выбирает явный идентификатор из каталога конкретного транспорта. При отсутствии подходящей модели или допустимого reasoning effort этап останавливается с причиной.

`balanced` выбирает medium для правок средней сложности. `quality` предпочитает GPT-6.2-Sol для таких правок и использует high для сложных правок. Параметр `routing.max_automatic_reasoning_effort` ограничивает все профили сверху. `routing.preferred_models` задаёт допустимые варианты автоматического выбора по подписке. `routing.excluded_model_patterns` поддерживает glob-шаблоны без учёта регистра. Обе настройки `allow_premium_models` и `allow_premium_fallback` должны быть включены для повторной попытки с моделью под дополнительным шаблоном исключения.

Astra доступна только при явном выборе slug для обычной задачи через `ask --model`, флаги модели команды `auto` или `workflow[].model`. Живые диагностики и бенчмарки исключают Astra. Проверка авторизации использует статус входа и каталог. По умолчанию бенчмарки ограничены одним прогоном на стратегию. [Конфигурация](configs/default.yaml) · [Лимиты и сценарии запусков](docs/BENCHMARKS.md)

## R13 · Живая проверка

Запустите `./scripts/live-validation.sh` из обычного терминала macOS. Скрипт покажет план, запросит подтверждение и сохранит `report.json` и `report.md` в отдельном каталоге. [Сценарии, бюджет и чтение отчёта](docs/BENCHMARKS.md#r13--живая-валидация)

## R14 · Режимы и ресурсный бюджет

`kapell auto` и `kapell run` с конфигурацией по умолчанию выбирают маршрут локально. Для явного выбора используйте `--mode fast`, `--mode direct` или `--mode deep`. Причина выбора, эскалации и usage доступны через `kapell inspect <task-id>`.

Если задача остановилась в `waiting_for_budget`, задайте только нужные изменения в YAML, например `resources: {max_turns: 8}`, и выполните `kapell resume <task-id> --resources limits.yaml`. Ранее сохранённые результаты и попытки продолжают учитываться. [Маршруты и ограничения](docs/ARCHITECTURE.md#r14--адаптивное-исполнение)
