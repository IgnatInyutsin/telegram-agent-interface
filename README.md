# telegram-agent-interface

Персональный MCP-шлюз **уведомлений** для агентов OpenCode: помогает другим ботам/агентам отправлять вам уведомления в Telegram через вашего бота. Можно подключать нескольких ботов и выбирать, через какого отправить уведомление.

**Важно:** этот сервис не управляет todo, задачами, расписанием или напоминаниями — todo и расписание живут в отдельном боте/сервисе (`telegram-schedule`). Здесь только односторонняя отправка уведомлений в Telegram.

Go, один бинарник, SQLite, без планировщика и без доступа в интернет, кроме Telegram Bot API.

## Как устроен доступ

- **Однократная авторизация API-ключом на сессию OpenCode.**
  - Первый вызов инструмента из новой сессии должен прийти с `Authorization: Bearer <API_KEY>` (ключ создаётся командой `key create`, в БД хранится только SHA-256).
  - Сервер привязывает ключ к `session_id` из `_meta["ai.opencode/sessionID"]` и запоминает сессию в БД.
  - Повторные вызовы из этой же сессии работают **без заголовка Authorization**.
  - Другая сессия без ключа получает отказ; с чужим/уже привязанным ключом — тоже отказ.
  - Имя/название сессии (из OpenCode API) обновляется при вызовах, но владение определяется только `session_id`, поэтому переименование сессии ничего не ломает.
- **Владелец и боты.** Ваш Telegram user ID (`TELEGRAM_USER_ID`, например `280381658`) закрепляется в таблице `users` как единственный владелец; каждый бот привязан к этому пользователю (`owner_telegram_user_id`). Рекомендуемый сценарий: вы создаёте нового бота в @BotFather, нажимаете в нём `/start`, присылаете токен в нужную сессию OpenCode, агент вызывает `add_bot(name, token)`. Бот сохраняется за этой сессией и виден/доступен только ей. Второй агент/сессия не видит и не может использовать, удалить или повторно добавить чужого бота (уникальность токена и `bot_id` глобальная). Опциональный `TELEGRAM_BOT_TOKEN` в env задаёт основного бота уведомлений (`main`) для первой сессии; это должен быть отдельный бот уведомлений, не todo-бот.
- **`chat_id` у каждого бота свой.** При `add_bot` (и при добавлении основного бота) сервер вызывает `getMe`, затем `getUpdates` у этого бота и берёт `message.chat.id` только из приватного сообщения от владельца (`message.from.id == TELEGRAM_USER_ID`); сообщения других пользователей и группы игнорируются. Без сообщения от владельца (например, `/start`) бот не добавляется. Получатель всегда один — владелец; в MCP нельзя указать произвольный `chat_id`.
- **Todo-бот запрещён.** `FORBIDDEN_BOT_IDS` / `FORBIDDEN_BOT_USERNAMES` (например, `9187363382`, `schedule_ignat_agent`) не дают добавить через MCP бота, используемого другим сервисом; этот шлюз никогда не отправляет через todo-бота.
- **Токены ботов** шифруются AES-256-GCM (`TOKEN_ENC_KEY` в env) и никогда не возвращаются в ответах, ошибках и логах.

## Инструменты MCP

| Инструмент | Описание |
|---|---|
| `send_message(text, bot?)` | Отправить уведомление в фиксированный чат пользователя. `bot` — имя, `@username` или числовой id; если не указан — бот по умолчанию. Текст: 1–4096 символов. |
| `add_bot(name, token, make_default?)` | Добавить нового бота по токену BotFather. Токен проверяется через `getMe`/`getUpdates`/`getChat` (пользователь должен нажать `/start` у нового бота), `chat_id` берётся из сообщения владельца этому боту, токен сохраняется зашифрованным и привязывается только к текущей сессии. |
| `list_bots()` | Список ботов сессии: имя, `@username`, bot_id, default, primary. Без токенов. |
| `set_default_bot(bot)` | Выбрать бота для `send_message` без параметра `bot`. |
| `remove_bot(bot)` | Удалить дополнительного бота и стереть его токен. Основного бота удалить нельзя. |

MCP-сервер не возвращает `instructions` и ничего не добавляет в системные промпты. Есть лимит частоты отправки (`RATE_LIMIT_PER_MINUTE`).

## CLI

CLI использует ту же БД (`DB_PATH` или `~/.local/share/telegram-agent-interface/agents.db`):

```sh
telegram-agent-interface key create --label opencode          # печатает новый API-ключ один раз
telegram-agent-interface key create --label work --session ses_xxx  # сразу привязать к сессии
telegram-agent-interface key list                             # ключи/сессии/активность, без токенов
telegram-agent-interface key revoke --session ses_xxx
telegram-agent-interface key revoke --id 1
telegram-agent-interface run                                  # запуск MCP-сервера (по умолчанию)
```

## Конфигурация (env)

| Переменная | Обязательно | По умолчанию | Описание |
|---|---|---|---|
| `TELEGRAM_USER_ID` | да | — | ваш Telegram user ID — единственный владелец; по нему ищется сообщение владельца новому боту |
| `TELEGRAM_BOT_TOKEN` | нет | — | опциональный токен основного бота уведомлений (`main`); не todo-бот |
| `FORBIDDEN_BOT_IDS` | нет | — | через запятую id ботов, которые запрещено добавлять (например, todo-бот) |
| `FORBIDDEN_BOT_USERNAMES` | нет | — | через запятую `@username` запрещённых ботов (например, `schedule_ignat_agent`) |
| `TOKEN_ENC_KEY` | да | — | 64 hex-символа (32 байта) для AES-256-GCM шифрования токенов ботов |
| `DB_PATH` | нет | `~/.local/share/telegram-agent-interface/agents.db` | файл SQLite |
| `LISTEN_ADDR` | нет | `127.0.0.1:8788` | адрес MCP-сервера |
| `RATE_LIMIT_PER_MINUTE` | нет | `30` | лимит сообщений на сессию в минуту (0 — без лимита) |
| `OPENCODE_SERVICE_FILE` | нет | `~/.local/state/opencode/service.json` | файл с URL/паролем локального API OpenCode для названий сессий |
| `TELEGRAM_API_BASE` | нет | `https://api.telegram.org` | переопределение Bot API (тесты/разработка) |

Секреты лежат в `~/.config/telegram-agent-interface/env` (права `600`), в репозиторий не коммитятся.

## База данных

`agents.db` (права `600`):
- `api_keys` — хеши API-ключей и привязка к `bound_session_id`, активность, отзыв;
- `sessions` — `session_id`, `display_name` (название сессии OpenCode), время;
- `users` — закреплённый владелец: `telegram_user_id` (единственный);
- `bots` — боты сессии: имя, `bot_id`, `@username`, `token_hash`, `token_encrypted`, `owner_telegram_user_id`, `chat_id` (свой для каждого бота), `is_default`, `is_primary`;
- `usage_log` — кто (`session_id`) и через какого бота что отправил, `message_id` Telegram.

Plaintext-токены ботов в БД не хранятся.

## Запуск (systemd user)

```sh
make build
systemctl --user daemon-reload
systemctl --user enable --now telegram-agent-interface.service
systemctl --user status telegram-agent-interface.service
journalctl --user -u telegram-agent-interface.service -f
```

Юнит: `~/.config/systemd/user/telegram-agent-interface.service`, env: `~/.config/telegram-agent-interface/env`. Health: `GET http://127.0.0.1:8788/healthz`.

## Подключение в OpenCode

Глобально в `~/.config/opencode/opencode.json`:

```jsonc
{
  "mcp": {
    "servers": {
      "telegram-agent-interface": {
        "type": "remote",
        "url": "http://127.0.0.1:8788/mcp",
        "oauth": false,
        "protocol": "legacy",
        "headers": {
          "Authorization": "Bearer <API_KEY>"
        }
      }
    }
  }
}
```

После первого вызова из сессии ключ закрепляется за её `session_id` в БД; дальнейшие вызовы этой сессии работают и без заголовка. Инструменты в Code Mode доступны как `tools["telegram-agent-interface"].send_message` и т.д.

## Тесты

```sh
make test
make test-race
go vet ./...
```

Тесты не обращаются к настоящему Telegram/OpenCode: используются фейковый Bot API (`internal/telegramtest`), фейковый резолвер названий сессий, временная SQLite и управляемые часы. Покрыты: миграции и хранение секретов, шифрование AES-GCM, однократная авторизация и изоляция сессий, отказы чужим агентам, привязка/отзыв ключей, добавление/выбор/удаление ботов, проверка `getMe`/`getChat`, ошибки Telegram API без утечки токенов, лимит частоты, запись `usage_log`, отсутствие `instructions`, сквозной тест запуска сервиса.
