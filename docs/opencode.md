# OpenCode-воркеры в CLI AI Gateway: установка, провайдеры и модели

OpenCode подключён к шлюзу пятым типом CLI-воркера (`opencode-*`) наравне с
`claude-*`, `codex-*`, `gemini-*`, `agy-*`. Адаптер
(`internal/executor/opencode`) гоняет запиненную версию CLI (по умолчанию
`1.3.10`, build-arg `OPENCODE_VERSION` в `Dockerfile`) в headless-режиме
`opencode run --format json --pure --thinking` внутри изолированного
контейнера с отдельным volume под авторизацию и сессии.

Один воркер OpenCode может фронтить **любого провайдера**, который
поддерживает сам OpenCode (Anthropic, OpenAI, Google, OpenRouter, Ollama,
кастомные OpenAI-compatible и т.д.) — авторизация задаётся внутри контейнера
на каждый провайдер отдельно.

## 1. Добавление воркера

```bash
# Добавить контейнер opencode-1 (следующий свободный номер)
make agent-add TYPE=opencode

# Несколько копий / произвольное имя
make agent-add TYPE=opencode COUNT=2
make agent-add TYPE=opencode NAME=opencode-work

# Для новых установок — сразу в пуле при init (по умолчанию OPENCODE_COUNT=0)
make init OPENCODE_COUNT=1
```

`agent-add` сам: пересобирает `compose.workers.yaml`/`workers.models.yaml`,
собирает образ `cli-ai-worker-opencode:local`, поднимает контейнер
`opencode-1` с volume `opencode_1_home` и регистрирует провайдера в уже
работающем gateway через `/admin/api/models` — перезапуск gateway не нужен.

> ⚠️ Если gateway на сервере собран до поддержки OpenCode (нет провайдера
> `opencode` в реестре), сначала пересоберите образ gateway:
> `docker compose up -d --build gateway` (целевой rebuild, не `make up` —
> полный rebuild заодно пересобирает образы codex/gemini, что долго и
> сейчас на свежей базе `worker-node-base` может упасть на отсутствии npm).

Проверка:

```bash
make agent-ls                       # opencode-1, provider opencode, http://opencode-1:9090
curl -s http://127.0.0.1:7070/ready | grep -o '"opencode-1":{[^}]*}'   # ready: true
docker compose exec opencode-1 opencode --version   # 1.3.10
```

## 2. Авторизация провайдеров (обязательно)

Воркер без авторизации готов (`ready: true` — проверяется только наличие
бинарника), но модели не заработают. Логин интерактивный, внутри контейнера:

```bash
make opencode-login ACCOUNT=1       # opencode-1
make opencode-login ACCOUNT=2       # opencode-2
make agent-login NAME=opencode-work # произвольный контейнер
```

Внутри: выберите провайдера (Anthropic, OpenAI, Google, OpenRouter, Ollama
и др.), далее — OAuth-подписка в браузере или вставка API-ключа. Учётные
данные пишутся в `~/.local/share/opencode/auth.json` **внутри volume
`opencode_1_home`** и переживают пересоздание контейнера. Проверка:

```bash
docker compose exec opencode-1 opencode auth list   # список провайдеров с учётками
```

Нюансы:

- Авторизация OpenCode в worker-режиме идёт через его `auth.json`. Переменные
  вида `ANTHROPIC_API_KEY` из окружения контейнера в санитизированное
  окружение CLI **не пробрасываются** (так задумано: адаптер сам формирует
  env), поэтому «просто задал ключ в `.env`» не сработает — используйте
  `opencode auth login` (или пропишите ключ в конфиг OpenCode в volume).
  Вне Docker (локальный бинарь, `configs/config.example.yaml`) ключи можно
  передать через поле `env:` модели.
- Для локальных/бесплатных провайдеров (Ollama на хосте/LAN) OAuth не нужен,
  но OpenCode должен видеть сервер: каталог моделей строится по
  `settings.baseURL` провайдера в конфиге OpenCode внутри volume —
  проще всего один раз выполнить `opencode auth login` и выбрать
  соответствующий локальный провайдер, либо завести его через
  `~/.config/opencode/opencode.json` в volume (см. документацию OpenCode
  про custom providers).

## 3. Публикация моделей в шлюзе

Скрытые воркеры (`public: false`) в `GET /v1/models` не попадают — модель
нужно опубликовать явно:

1. Откройте Web-админку шлюза (`http://<хост>:7070/admin/`).
2. Вкладка **Providers** → провайдер `opencode-1` → **Refresh models**.
   Шлюз выполнит `opencode models` внутри воркера и покажет список
   `provider/model` авторизованных провайдеров. До логина список может быть
   пустым или состоять только из публичных моделей — это нормально.
3. Выберите нужные подмодели и опубликуйте как отдельные публичные модели
   (или соберите из них composite pool, см. шаг 4).

ID подмодели — строго в формате **`provider/model`**, например:

```
anthropic/claude-sonnet-4-5
openai/gpt-5-codex
google/gemini-2.5-pro
ollama/qwen3:8b
openrouter/deepseek/deepseek-chat-v3
```

Именно это значение пишется в `provider_model` публикуемой модели. Голый
id без префикса провайдера (`claude-sonnet-4-5`) адаптер не передаёт в CLI —
тогда сработает модель по умолчанию из конфига OpenCode в volume воркера.

Альтернатива админке — статическая запись воркера (как генерирует
`scripts/workers.sh` в `workers.models.yaml`), с явной подмоделью:

```yaml
  - id: opencode-1
    provider: opencode
    worker_url: http://opencode-1:9090
    model: anthropic/claude-sonnet-4-5
    timeout_seconds: 600
    max_concurrent: 4
    fs_access: workspace-read
    public: false
```

Для публикуемых моделей шлюз выводит `context_length` в `GET /v1/models`
(для провайдера `opencode` — 200000), клиенты не откатываются к 8192.

## 4. Сборные модели (пулы) с OpenCode

Вкладка **Models → New Composite Model** в админке: миксовать можно
однородно (несколько `opencode-*`) и разнородно (`codex → opencode → agy`)
с приоритетами и стратегией `priority_order`/`round_robin` внутри тира.
При rate-limit/quota подмодели шлюз ставит cooldown на пару
`(provider_id, provider_model)` и сам переходит на следующего кандидата,
включая OpenCode-воркеры.

Учтите: продолжение сессии (`previous_response_id`, `--session` у CLI)
работает только на том же воркере. Если pool ротирует запросы между
`opencode-1` и `opencode-2`, шлюз сам деградирует в историю файлом
`context.md` — ответы не ломаются, но контекст едет текстом, а не сессией CLI.

## 5. Использование из клиентов

Опубликованная модель доступна по обычному OpenAI-compatible API шлюза:

```bash
set -a && . ./.env && set +a

curl -s http://127.0.0.1:7070/v1/models \
  -H "Authorization: Bearer $GATEWAY_API_KEY"

curl -s http://127.0.0.1:7070/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" -H "Content-Type: application/json" \
  -d '{"model":"opencode-1-claude-sonnet","messages":[{"role":"user","content":"Привет"}],"max_completion_tokens":1024}'

# Стриминг и Responses API — аналогично остальным CLI-воркерам:
curl -sN http://127.0.0.1:7070/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" -H "Content-Type: application/json" \
  -d '{"model":"opencode-1-claude-sonnet","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"Привет"}]}'
```

Поддерживается: system/developer инструкции, multi-turn история и tool
результаты, клиентские `tools` (уходят в воркер как MCP-сервер `gateway` —
модель вызывает их сама, шлюз возвращает `finish_reason: tool_calls`),
`reasoning_effort` (→ `--variant` OpenCode), `response_format`
(JSON-правило в instructions), `temperature`/`max_*_tokens`/`stop`/`seed`
(принимаются API шлюза; CLI-исполнители их не энфорсят), картинки —
файлами из `/v1/files` (модель читает их native read-инструментом).

### КБ (база знаний)

В КБ отдельная настройка не нужна: заведите провайдера типа
`openai_compatible` («Шлюз») с base URL шлюза и ключом, импортируйте модели
из `/v1/models` и добавьте нужную `opencode-1-*` модель с capabilities:
`chat_completions: true`, `tools: true`, `parallel_tool_calls: false`,
`prompt_cache_key: true`, `max_tokens_parameter: false`,
`interleaved_reasoning: false`, `images: false`. Совместимость KB-сценариев
(TaskAgent с tools, probe, streaming, Responses API) покрыта тестом
`TestKB_OpencodeWorkerTaskAgentAndConnectionProbe` в `tests/kb_compat_test.go`.

## 6. Права инструментов (политика шлюза)

| Конфиг модели воркера | Агент OpenCode | Что разрешено |
|---|---|---|
| `fs_access: workspace-read`, `allow_commands: false` (дефолт) | `plan` | чтение/поиск по staged workspace; `edit`, `bash`, `task`, веб — запрещены, выход за пределы workspace запрещён |
| `workspace-write` или `allow_commands: true` | `build` | правки в workspace; bash — только при `allow_commands: true` |

Явный `sandbox_mode: plan|build` в конфиге модели переопределяет выбор
агента. Системный промпт шлюза передаётся файлом из поля `instructions`
конфига OpenCode, snapshots выключены, шаринг сессий выключен, внешние
плагины отключены (`--pure`).

## 7. Обновление версии OpenCode

Версия запинена в `Dockerfile` (`ARG OPENCODE_VERSION=1.3.10`): формат
событий `run --format json` и схема конфига меняются между мажорными
версиями. Для апгрейда:

1. Поднять версию: `docker compose build --build-arg OPENCODE_VERSION=<x.y.z> opencode-1`
   (или править ARG в `Dockerfile`) и пересоздать контейнер:
   `docker compose up -d opencode-1`.
2. Проверить адаптер: `go test ./internal/executor/ -run TestOpencodeAdapter`
   и KB-тест `go test ./tests/ -run TestKB_Opencode` — при потере
   совместимости формата событий править парсер в
   `internal/executor/opencode/opencode.go` по факту (снять фикстуру:
   `opencode run --format json` на тестовой задаче).
3. Авторизация в volume сохраняется, логин заново не нужен.

## 8. Удаление и диагностика

```bash
make agent-ls                                   # список воркеров и volumes
make logs SERVICE=opencode-1                    # логи воркера (stdout CLI в NDJSON, ошибки — в stderr)
make agent-rm NAME=opencode-1                   # убрать контейнер (volume с логином сохраняется)
make agent-rm NAME=opencode-1 PURGE_VOLUME=1    # убрать контейнер и volume с авторизацией
docker compose exec opencode-1 opencode auth list
docker compose exec opencode-1 opencode models  # что видит сам CLI
```

Типовые проблемы:

| Симптом | Причина / лечение |
|---|---|
| `Model not found: provider/model` от OpenCode | id не совпадает с выводом `opencode models` в воркере (проверьте `docker compose exec opencode-1 opencode models`) |
| Список моделей пуст после Refresh | в воркере нет авторизации — выполнить шаг 2 |
| `authentication failed … re-authenticate the CLI` | истёк токен подписки — `make opencode-login ACCOUNT=N` заново |
| `<model> does not support tools` | OpenCode отклоняет модель без tool-calling (например, некоторые локальные Ollama-модели) — выбрать другую подмодель |
| Первый запуск медленный | однократная миграция БД OpenCode в volume + загрузка каталога моделей; последующие старты быстрые |
| Раунды без продолжения сессии | норма для stateless-клиентов (полная история в `prompt.md`); resume работает через `previous_response_id` на том же воркере |
