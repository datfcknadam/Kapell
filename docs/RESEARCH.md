# Исследование

Проверено 13 декабря 2026 г. Все девять адресов открываются как публичные страницы GitHub. Лицензии ниже относятся к видимым исходникам, а не к подключаемым сервисам.

| Проект | Что изучено и решение |
| --- | --- |
| [Codex](https://github.com/openai/codex) | Apache-2.0. Локальный агент, sandbox, сессии, JSONL. Используем установленный CLI, не копируем harness. |
| [Augani/agent-orchestrator](https://github.com/Augani/agent-orchestrator) | MIT. Codex-плагин с контрак­тами задач, запуском разных CLI, уточнениями и review gate. Берём подход с различимыми событиями ожидания и отказа. |
| [claude-orchestrate](https://github.com/midego1/claude-orchestrate) | MIT. Плагин и переносимые инструкции с выбором уровня модели, evidence gate и ограничением исправлений. Локальные проверки и бюджет повторов реализуем в движке. |
| [Orchestrator.inc](https://github.com/OrchestratorInc/agent-orchestrator) | Apache-2.0. Рабочие деревья, долгоживущие сессии агентов, CI и PR. Полезный образец изоляции и событий, продукт шире локального CLI. |
| [Cezar](https://github.com/open-mercato/cezar) | MIT. Параллельные агенты и worktree, локальный десктоп и удалённый relay. Берём модель изолированного изменения, relay здесь не нужен. |
| [Happier](https://github.com/happier-dev/happier) | MIT. Клиенты, шифрованные сессии, запуск и возобновление агентов через их собственные интерфейсы. Берём разделение сессии провайдера и состояния задачи. |
| [OpenCode](https://github.com/anomalyco/opencode) | MIT. Самостоятельный агент и CLI, собственная авторизация и сессии. Интеграция через подтверждённый машинный контракт конкретной версии CLI. |
| [LiteLLM](https://github.com/BerriAI/litellm) | Открытые и коммерческие компоненты. API gateway с fallback, охлаждением после rate limit и учётом цены. Прокси добавляет инфраструктуру и не заменяет локальные подписочные агенты. |
| [RouteLLM](https://github.com/lm-sys/RouteLLM) | Apache-2.0. Обучаемый выбор сильной или дешёвой модели и воспроизводимая оценка. Полезен после сбора сопоставимых результатов, исходно применяем детерминированные правила. |

## Codex

[CLI exec](https://developers.openai.com/codex/noninteractive) предоставляет JSONL, идентификатор потока, финальный ответ, usage при наличии и возобновление. Установленный CLI 0.177.3 сообщил об авторизации ChatGPT. Для MVP выбираем subprocess, сохраняем thread ID и агрегированные события. Внешняя операция и транзакция SQLite независимы, поэтому незавершённое редактирование требует сверки worktree.

[SDK](https://developers.openai.com/codex/sdk) предоставляет программный интерфейс к агенту, включая потоковые события. Для Go CLI subprocess исключает дополнительный runtime. [App-server](https://developers.openai.com/codex/app-server) предоставляет JSON-RPC, каталог моделей с reasoning effort, thread resume, turn interrupt, usage и account/rateLimits/read. Он предпочтителен для полноценного управления сессиями и точной доступной квоты.

## ChatGPT Plus

Для обычной переписки в ChatGPT не найден публичный документированный интерфейс создания или чтения диалога локальным приложением. Используем экспорт запроса пользователю и импорт ответа. Условия ограничивают автоматическое извлечение данных или ответов из сервиса. [OpenAI Terms of Use](https://openai.com/policies/terms-of-use/)

### Sign in with ChatGPT для локального приложения

OpenAI описывает отдельный OAuth-путь для локальных open-source приложений. Клиент начинает регистрацию с `dynamic_agent_client`, стабильного идентификатора хоста и имени `Kapell`. После согласия он получает выданный OAuth client ID и обменивает код с PKCE S256 без client secret. Существующий вход Codex через ChatGPT подтверждает авторизацию для Codex. Для Kapell нужен отдельный выданный токен со scope `chatgpt.tokens.use.direct`. В предоставленном дереве отсутствуют лицензия и подтверждение статуса open-source проекта. Согласие и выдачу токена для Kapell проверить не удалось. [Условия OSS](https://developers.openai.com/siwc/token-sharing-open-source) · [Регистрация и согласие](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)

Реализация после подтверждения условий должна валидировать state, подпись ID token, issuer, audience, срок действия и nonce. Выданный client ID привязывается к проверенному аккаунту и регистрации workspace. Для macOS токены следует хранить в Keychain. Обновление вращающихся refresh-токенов должно быть сериализовано на регистрацию, а сохранение нового комплекта атомарно. Контекст запросов хранится локально отдельно от credentials. [Управление сессиями](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions)

Авторизованный токен используется с публичным `POST https://api.openai.com/v1/responses`. Preview требует HTTP SSE с `store: false`, `stream: true`, массивом `input` с необходимой историей и без `previous_response_id`. Нужно дождаться `response.completed`. При использовании app-server приложение передаёт свежий токен через переменную окружения дочернего процесса, перезапускает процесс при обновлении и возобновляет локальный thread. Для автоподбора модели каталог служит источником кандидатов. Доступность модели и reasoning effort подтверждается завершённым запросом с выбранной комбинацией. [Inference](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference) · [App-server](https://developers.openai.com/siwc/token-sharing-open-source/codex-app-server) · [Preview](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations)

Публичные OpenID discovery и JWKS вернули JSON при внешней проверке. Запросы к authorize и token без нужных параметров дошли до сервиса и вернули ошибку. В shell текущей сессии DNS не разрешает даже контрольный `example.com`, запущен Seatbelt с сетевым ограничением. Обмен кода, refresh и авторизованный запрос Responses в этой среде не проверены. [OpenID discovery](https://auth.openai.com/.well-known/openid-configuration) · [JWKS](https://auth.openai.com/.well-known/jwks.json)

### Что известно о лимитах

OpenAI документирует общий пятичасовой лимит Plus для приложений, использующих ChatGPT plan usage. Документация также отдельно описывает ограничения режимов Codex и показывает пользователю расход в настройках ChatGPT. В наблюдениях Kapell суммы лимитов Codex и обычного ChatGPT, доступность моделей общего назначения и влияние effort на квоту остаются `unknown`. Codex app-server может вернуть окна через `account/rateLimits/read`. Это наблюдение по Codex, а токены успешного turn и проценты использованного окна являются разными измерениями. [Правила ChatGPT и Codex](https://help.openai.com/en/articles/20001625-understanding-chatgpt-and-codex-usage-limits) · [Учёт SIWC](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions) · [Codex app-server](https://learn.chatgpt.com/docs/app-server)

## Переиспользование

Cobra, YAML, SQLite, Git, ripgrep, sandbox и авторизация установленного агента. Собственный код отвечает за выбор исполнителя, фиксацию переходов и попыток, компактный handoff, локальные проверки, управление ожиданием и расходом. Для локального текстового исполнения подходит документированный [Ollama Chat API](https://docs.ollama.com/api/chat).

У OpenCode V2 есть `run --format json` и standalone. Контракт V1 отличается. Для нативного адаптера нужны подтверждённая версия CLI, проверяемая модель тарификации и запрет нежелательных инструментов. Claude Code предоставляет официальный headless режим, но для сторонних интеграций необходимо соблюдать ограничения по использованию подписочного OAuth. Kapell не переносит и не собирает учётные данные Claude. [OpenCode CLI](https://opencode.ai/docs/cli/commands) · [OpenCode policies](https://opencode.ai/docs/policies/) · [Anthropic usage and authentication](https://code.claude.com/docs/en/legal-and-compliance)

Профиль выполнения Codex задаёт явный доступ к рабочему дереву и минимуму системных путей. Доступность каталога и квот проверяется через документированные app-server RPC, а выполнение идёт через CLI JSONL. [Codex permissions](https://learn.chatgpt.com/docs/permissions) · [Codex app-server](https://learn.chatgpt.com/docs/app-server)

## Накладные расходы Codex в R10.2

Минимальный запрос пользователя включает 22 353 входных токена, из них 12 928 cached и 9 425 uncached. Событие usage показывает сумму. Долю каждого компонента можно оценить только парными замерами с одной моделью, одним effort и одинаковым запросом.

| Источник | Что можно проверить |
|---|---|
| Базовые системные инструкции и инструменты | Codex формирует базовый prompt и схемы рабочих инструментов. Публичный Responses API с SIWC позволяет измерить минимальный текстовый запрос без локальных инструментов. |
| MCP, плагины, Apps, хуки и web search | Для запуска Kapell заданы настройки через `-c` и `--disable`. Exec использует `--ignore-user-config`. Для точного сравнения меняйте по одному параметру и учитывайте требования устройства и доверенную конфигурацию проекта. |
| Skills | `skills.include_instructions=false` убирает автоматически добавляемые инструкции. `skills.config` позволяет отключать конкретные skills по имени или пути, а `skills.bundled.enabled=false` предусмотрен для доверенной конфигурации проекта. |
| Инструкции репозитория | Сравните временные репозитории с одинаковым содержимым и различающимся `AGENTS.md`. Флаг игнорирования пользовательского TOML сам по себе не отключает инструкции проекта. |
| Память | Для ролей Kapell передаёт `--disable memories`. Сравнивайте с тем же запросом и включённой памятью в контрольном запуске. |
| Конфигурация и история | Codex поддерживает `--profile`, одноразовые `-c` и `--disable`. Проверьте конфигурацию вместе с результатом нового thread, продолжения в том же процессе и resume по ID. |

[Конфигурация Codex](https://learn.chatgpt.com/docs/config-file/config-reference) · [CLI](https://learn.chatgpt.com/docs/developer-commands?surface=cli) · [App-server](https://learn.chatgpt.com/docs/app-server)

Профили planner, reviewer и summarizer отключают память и автоматические инструкции skills. Implementer отключает память и сохраняет инструкции skills. Все роли используют разрешения текущего этапа и параметры дочернего процесса. Kapell не записывает глобальный TOML. Для обычных текстовых задач используйте уже настроенный локальный провайдер Ollama, если он подходит по качеству. Для модели ChatGPT на подписке лёгким транспортом после согласия станет прямой Responses API. [Responses API через SIWC](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference)

### Подключение Kapell к SIWC

1. Для локального OSS preview опубликуйте исходники Kapell с лицензией и подтвердите применимость условий preview. Для коммерческой или удалённо размещённой интеграции заполните форму OpenAI. При выданном доступе к управляемой регистрации владелец организации OpenAI Platform или участник с правом OAuth apps Manage создаёт приложение, указывает точный callback и отправляет его на review. [OSS preview](https://developers.openai.com/siwc/token-sharing-open-source) · [Управляемая регистрация](https://developers.openai.com/siwc/request-client-id)
2. В локальном OSS flow Kapell сохраняет стабильный `ext_agent_host_id` и запускает HTTP callback, например `http://127.0.0.1:1455/auth/callback`. При первом входе открывает `https://auth.openai.com/api/accounts/authorize` с `response_type=code`, точным `redirect_uri`, `client_id=dynamic_agent_client`, `agent_name_hint=kapell`, PKCE S256, state, nonce и ресурсом `https://api.openai.com/v1`. Пользователь выбирает аккаунт и подтверждает `openid profile email offline_access resource.invoke chatgpt.tokens.use.direct`. Callback возвращает выданный приложению `client_id`. При последующем входе используется выданный ID. [Протокол регистрации](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)
3. Обменяйте код POST-запросом к `https://auth.openai.com/api/accounts/oauth/token` с `grant_type=authorization_code`, выданным `client_id`, `code`, `code_verifier`, тем же `redirect_uri` и `resource`. Проверьте выданные scopes и ID token, храните токены Kapell в Keychain и обновляйте их по официальному flow. [Токены и сессии](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions)
4. С полученным OAuth access token выполните запрос публичного `/v1/models` и минимальный SSE запрос к `/v1/responses` с `store: false`, `stream: true`, дождитесь `response.completed`. Для coding-задач официальный способ использовать тот же тип токена через app-server задаёт `ACCESS_TOKEN` только дочернему процессу и использует публичный Responses provider. [Прямой inference](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference) · [Настройка app-server](https://developers.openai.com/siwc/token-sharing-open-source/codex-app-server)
