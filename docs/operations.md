# CLI AI Gateway — Развёртывание в Docker с нуля, пул воркеров (`N` агентов) и Web-админка

Практическая инструкция по развёртыванию **CLI AI Gateway** на чистом сервере (Ubuntu / Linux / macOS) с произвольным числом изолированных контейнеров под каждого CLI-агента (`claude-*`, `codex-*`, `gemini-*`, `agy-*`, `opencode-*`), подключению удалённого Ollama, авторизации и управлению через Web-админку (`/admin/`).

---

## 1. Архитектура: контейнер на каждый аккаунт / модель

Ни один CLI-клиент не ставится на хост. Для **каждого экземпляра** любого агента поднимается свой Docker-контейнер и свой persistent volume:

```text
Client -> POST /v1/responses -> gateway (7070, бинарников CLI нет)
                                  |-- http://claude-1:9090 -> claude-1 (claude + volume claude_1_home)
                                  |-- http://claude-2:9090 -> claude-2 (claude + volume claude_2_home)
                                  |-- http://codex-1:9090  -> codex-1  (codex  + volume codex_1_home)
                                  |-- http://codex-2:9090  -> codex-2  (codex  + volume codex_2_home)
                                  |-- http://agy-1:9090    -> agy-1    (agy    + volume agy_1_home)
                                  |-- http://opencode-1:9090 -> opencode-1 (opencode + volume opencode_1_home)
                                   |-- ... (любое число agy-N / codex-N / claude-N / gemini-N / opencode-N)
                                  `-- http://<ip>:11434    -> удалённый Ollama-сервер
```

Как это работает под капотом:
- **`docker.sock` не монтируется**: `gateway` общается с воркерами по HTTP (`-worker` на `:9090`, токен `GATEWAY_WORKER_TOKEN`, пакет `internal/worker`).
- **Нет жёсткого лимита на количество контейнеров**: скрипт [scripts/workers.sh](../scripts/workers.sh) хранит список контейнеров в `.workers` и генерирует `compose.workers.yaml` и `workers.models.yaml` (читается шлюзом через `GATEWAY_WORKERS_CONFIG`, поверх [configs/config.docker.yaml](../configs/config.docker.yaml)).
- **Изоляция и безопасность**: read-only rootfs, `uid 10001`, `cap_drop: [ALL]`, `no-new-privileges:true`, отдельный volume под `HOME` каждого контейнера.

---

## 2. Развёртывание на чистом Ubuntu-сервере с нуля

### Шаг 1. Базовые пакеты на хост

```bash
sudo apt-get update && sudo apt-get install -y ca-certificates curl git make
curl -fsSL https://get.docker.com | sudo sh
sudo usermod -aG docker "$USER"
# Перезайдите в SSH-сессию, чтобы применилась группа docker
```

### Шаг 2. Инициализация `.env` и стартового пула контейнеров

```bash
git clone <URL-репозитория> agy && cd agy

# Вариант A: стандартный набор (1 claude, 1 codex, 1 gemini, 3 agy):
make init

# Вариант B: сразу задать нужное количество каждого CLI (например 2 клода, 3 кодекса, 6 аги):
make init CLAUDE_COUNT=2 CODEX_COUNT=3 GEMINI_COUNT=1 AGY_COUNT=6
```

`make init` создаёт:
- `.env` со сгенерированными случайными секретами (`GATEWAY_API_KEY`, `GATEWAY_ADMIN_TOKEN`, `GATEWAY_WORKER_TOKEN`) и `COMPOSE_FILE=compose.yaml:compose.workers.yaml`;
- `.workers`, `compose.workers.yaml` и `workers.models.yaml` (все 4 файла в `.gitignore`, не загрязняют репозиторий).

### Шаг 3. Удалённый сервер Ollama (опционально)

Если Ollama запущен на другом сервере (например `10.0.0.50`):
1. На сервере с Ollama разрешите внешние подключения (`OLLAMA_HOST=0.0.0.0:11434`, порт `11434`).
2. Добавьте в `.env`:
   ```env
   GATEWAY_OLLAMA_BASE_URL=http://10.0.0.50:11434
   GATEWAY_OLLAMA_MODEL=qwen3
   ```
   При наличии `GATEWAY_OLLAMA_BASE_URL` модель `remote-ollama` включается автоматически. Несколько разных серверов/моделей Ollama можно добавить в любой момент через Web-админку (`/admin/` -> `+ Добавить модель`).

### Шаг 3b. Провайдер OpenRouter / RouterAI (опционально)

Провайдер типа `openrouter` — OpenAI-совместимый агрегатор RouterAI.ru (базовый URL по умолчанию `https://routerai.ru/api/v1`). Он добавляется в Web-админке (`/admin/` → `+ Добавить модель` → тип провайдера `openrouter`): URL подставится автоматически, а **токен указывается прямо в форме добавления** (поле «API-ключ / токен», обязательно для `openrouter`). Токен сохраняется в БД шлюза (`model_overrides.api_key`), переживает перезапуск и наружу отдаётся только флагом `has_api_key` (значение API никогда не возвращает; пустое поле при редактировании означает «не менять»). Из `.env` токен не читается. Конкретные апстрим-модели RouterAI затем публикуются как отдельные/composite-модели в Web-админке (список моделей провайдера подтягивается с `GET /v1/models`).

### Шаг 4. Сборка и запуск

```bash
make up
make ps
make agent-ls
```

---

## 3. Масштабирование: добавить или удалить контейнеры (`make agent-add` / `agent-rm`)

Добавить новые контейнеры можно в любой момент без правки YAML руками:

```bash
# Авто-нумерация следующего свободного слота:
make agent-add TYPE=agy                   # создаст agy-4 (затем agy-5, agy-6...)
make agent-add TYPE=agy COUNT=3           # создаст сразу 3 новых agy-контейнера
make agent-add TYPE=codex                 # создаст codex-2 (затем codex-3...)
make agent-add TYPE=claude                # создаст claude-2 (затем claude-3...)
make agent-add TYPE=gemini COUNT=2        # создаст gemini-2, gemini-3
make agent-add TYPE=opencode              # создаст opencode-1

# Произвольное имя или номер слота:
make agent-add TYPE=claude NAME=claude-work
make agent-add TYPE=codex SLOT=10         # создаст codex-10
```

Что делает `make agent-add`:
1. Добавляет строки в `.workers`, пересобирает `compose.workers.yaml` и `workers.models.yaml`.
2. Поднимает новые контейнеры через `docker compose up -d --build`.
3. Если `gateway` уже запущен — регистрирует новые модели сразу через `/admin/api/models` **без рестарта `gateway`**.

Удаление контейнера:

```bash
make agent-rm NAME=agy-5                  # удалит контейнер, volume agy_5_home сохранит
make agent-rm NAME=agy-5 PURGE_VOLUME=1   # удалит контейнер вместе с auth-томом
```

---

## 4. Авторизация агентов в контейнерах (`make *-login`)

Для каждого клиента есть единая `make`-команда с параметром `ACCOUNT=1|2|...` (по умолчанию `1`) или явным именем `NAME=...`:

```bash
# Claude Code CLI:
make claude-login                  # вход в claude-1
make claude-login ACCOUNT=2        # вход в claude-2
make claude-login NAME=claude-work # вход в произвольный контейнер claude-work

# Codex CLI (device auth без браузера):
make codex-login                   # вход в codex-1
make codex-login ACCOUNT=2         # вход в codex-2
make codex-login ACCOUNT=3         # вход в codex-3

# Gemini CLI:
make gemini-login                  # вход в gemini-1
make gemini-login ACCOUNT=2        # вход в gemini-2

# Antigravity CLI (agy):
make agy-login ACCOUNT=1           # вход в agy-1
make agy-login ACCOUNT=4           # вход в agy-4
make agy-login ACCOUNT=5           # вход в agy-5

# OpenCode CLI (opencode, напр. `make agent-add TYPE=opencode`):
make opencode-login ACCOUNT=1      # вход в opencode-1 (`opencode auth login`)

# Универсальная команда для любого контейнера:
make agent-login NAME=codex-2
```

Проверка готовности всех контейнеров:

```bash
curl -s http://127.0.0.1:7070/ready
```

---

### Особенности OpenCode-воркеров

- Добавление: `make agent-add TYPE=opencode` (или `OPENCODE_COUNT=N make init`; по умолчанию 0 — существующие пулы не меняются). Контейнер собирается из target `worker-opencode` в `Dockerfile`, авторизация — `make opencode-login ACCOUNT=N` (`opencode auth login` внутри контейнера, учётка лежит в volume `opencode_N_home`).
- Версия CLI запинена: `ARG OPENCODE_VERSION=1.3.10` в `Dockerfile`. Формат событий `opencode run --format json` и формат конфига (`OPENCODE_CONFIG_CONTENT`) версионно-специфичны — при апгрейде версии адаптер (`internal/executor/opencode`) нужно перепроверить.
- ID подмоделей — в формате `provider/model` (например, `anthropic/claude-sonnet-4-5`): именно это значение пишется в `provider_model` при публикации в админке (Refresh models выполняет `opencode models` внутри воркера). Голый ID без префикса провайдера адаптер пропускает — тогда работает модель по умолчанию из конфига CLI в volume.
- Права инструментов повторяют политику gateway: при `fs_access: workspace-read` и `allow_commands: false` (дефолт для сгенерированных воркеров) запускается read-only агент `plan` и запрещены `edit`/`bash`/`task`/`webfetch`/`websearch`/`codesearch`/`external_directory`; при `workspace-write`/`allow_commands: true` — агент `build` с редактированием. Системный промпт передаётся файлом instructions, snapshots отключены, шаринг сессий выключен.
- Серверные инструменты и клиентские tools вызывающей системы (например, KB TaskAgent с `read_file`) прокидываются в воркер как remote MCP-сервер `gateway` в per-run конфиге — совместимость с КБ проверена интеграционным тестом `TestKB_OpencodeWorkerTaskAgentAndConnectionProbe` (`tests/kb_compat_test.go`) и реальным бинарём против gateway MCP.

Полная инструкция по OpenCode-воркерам (установка, авторизация провайдеров, публикация моделей, пулы, обновление версии, диагностика) — в [docs/opencode.md](opencode.md).

## 5. Повседневное управление, логи и рестарт

```bash
make agent-ls                # таблица всех worker-контейнеров, worker_url и volume
make ps                      # статус Docker-контейнеров и healthcheck
make logs                    # логи gateway
make logs SERVICE=codex-2    # логи конкретного контейнера
make restart SERVICE=agy-4   # перезапуск одного воркера
make down                    # остановка (авторизации в volumes сохраняются)
make up                      # повторный запуск / обновление
```

---

## 6. Переменные окружения

| Переменная | Назначение |
| --- | --- |
| `COMPOSE_FILE` | В `.env`: `compose.yaml:compose.workers.yaml` |
| `CLAUDE_COUNT` / `CODEX_COUNT` / `GEMINI_COUNT` / `AGY_COUNT` / `OPENCODE_COUNT` | Стартовое число контейнеров при `make init` (по умолчанию `1/1/1/3/0`) |
| `GATEWAY_BIND_HOST` / `GATEWAY_PORT` | Host IP и порт публикации `gateway` (по умолчанию `127.0.0.1:7070`) |
| `GATEWAY_API_KEY` | Переопределяет клиентский Bearer-ключ для `/v1/*` |
| `GATEWAY_ADMIN_TOKEN` | Токен входа в Web-админку `/admin/` |
| `GATEWAY_WORKER_TOKEN` | Общий Bearer-токен между `gateway` и всеми воркерами (`:9090`) |
| `GATEWAY_OLLAMA_BASE_URL` / `GATEWAY_OLLAMA_MODEL` | Адрес и модель удалённого Ollama (включает `remote-ollama` автоматически) |
| `GATEWAY_WORKERS_CONFIG` | Автоматически задаётся `compose.workers.yaml` (`/etc/cli-ai-gateway/workers.yaml`) |
| `GATEWAY_LOG_LEVEL` | `debug`, `info`, `warn`, `error` |

---

## 7. Встроенная Web-админка (`/admin/`), конструктор моделей и API

Откройте `http://127.0.0.1:7070/admin/` (либо через SSH-туннель `ssh -L 7070:127.0.0.1:7070 user@server`) и войдите по `GATEWAY_ADMIN_TOKEN` из `.env`:
- **Провайдеры (скрытые воркеры) и выбор подмоделей (`Providers`)**: воркеры (`claude-*`, `codex-*`, `gemini-*`, `agy-*`, `opencode-*`, `remote-ollama`) создаются с `public: false` и не попадают в `/v1/models` напрямую. Во вкладке **Providers** можно посмотреть готовность каждого контейнера, обновить список доступных моделей конкретного провайдера (`GET /admin/api/providers/{id}/models?refresh=1`), добавить произвольное имя модели и опубликовать выбранные модели как отдельные публичные модели шлюза.
- **Конструктор сборных моделей (`Models` -> `New Composite Model`)**: сборка единой модели из нескольких целей `(provider_id, provider_model)` — как однотипных (например, 3× `agy`), так и смешанных (`codex` -> `agy` -> `claude`) с назначением **приоритета** (`Priority 1, 2, ...`) и стратегии внутри одного приоритета (`priority_order` или `round_robin`).
- **Охлаждение (Cooldown) и автопереключение**: при лимите/квоте на провайдере шлюз автоматически парсит время сброса из ответа (`Resets in ...`, `Try again in ...`, `Retry-After`, дата/время) либо берёт `default_cooldown_seconds`, ставит в cooldown именно пару `(provider_id, provider_model)` и прозрачно повторяет запрос на следующем доступном провайдере. Как только cooldown более приоритетного провайдера заканчивается (или сбрасывается кнопкой **Release**), трафик сразу возвращается на него.
- **Запуски, сессии, файлы, API-ключи и песочница SSE**: отображение фактического целевого провайдера/подмодели в runs/sessions, отмена зависших запусков (завершает `PGID` процесса внутри воркера), управление клиентскими ключами и тестирование опубликованных/сборных моделей в Playground.

После публикации отдельной или сборной модели (например, `agy-pool`) проверьте `/v1/models` и `/v1/responses`:

```bash
set -a && . ./.env && set +a
curl -s http://127.0.0.1:${GATEWAY_PORT:-7070}/v1/models \
  -H "Authorization: Bearer $GATEWAY_API_KEY"
curl -s http://127.0.0.1:${GATEWAY_PORT:-7070}/v1/responses \
  -H "Authorization: Bearer $GATEWAY_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"agy-pool","input":"Проверь сборную модель"}'
```

---

## 8. Локальный запуск бинарника (для разработки)

Цели для локальной разработки без Docker сохранены под префиксом `local-*`: `make build`, `make local-start`, `make local-status`, `make local-logs`, `make local-restart`, `make local-stop` ([scripts/gateway.sh](../scripts/gateway.sh), [deployments/cli-ai-gateway.service](../deployments/cli-ai-gateway.service)).
