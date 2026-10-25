# API Gateway

Минимальный Go reverse proxy для единого браузерного входа в Account-Service, Business Impact и Insight-Service. Gateway маршрутизирует запросы, ограничивает размер входящего тела, устанавливает CORS по точному списку origin и передаёт ответы upstream без буферизации бизнес-тел.

## Маршруты

| Внешний путь | Upstream-путь | Upstream |
| --- | --- | --- |
| `/api/account-service/...` | без изменения | `ACCOUNT_URL` |
| `/api/business-impact-service/...` | убрать только `/api/business-impact-service` | `BUSINESS_IMPACT_URL` |
| `/api/insight-service/...` | убрать только `/api/insight-service` | `INSIGHT_URL` |

Поэтому браузерный путь BI `GET /api/business-impact-service/v1/feed` становится upstream `GET /v1/feed`. Методы, query string, Authorization, Idempotency-Key, Content-Type, статус и значимые response headers проходят через Gateway. Для path-подстановки не используется нормализация; неоднозначные и traversal-пути отклоняются.

Публичные входы Account — login, refresh, users, docs и health — идут downstream без глобального списка JWT-маршрутов. Gateway не выпускает, не проверяет и не изменяет JWT. В Account токен получает клиент; BI самостоятельно проверяет Bearer token, настроенную audience `account-api` и членство в компании через Account. Gateway сохраняет исходную audience и не добавляет права. Клиент не передаёт `X-Service-Key`: Gateway удаляет такой заголовок вместе с входными `X-User-ID`, `X-Role`, `Forwarded` и `X-Forwarded-*`; `X-Forwarded-*` формируется заново по реальному входящему запросу. Прямой приватный вызов BI с `X-Service-Key`, если он нужен межсервисному процессу, остаётся отдельным server-to-server каналом и не настраивается в Gateway.

В проксируемых мутациях Gateway не включает `GetBody` и не делает собственный retry. Ключ `Idempotency-Key` передаётся downstream без изменений. Лимит тела по умолчанию — 25 MiB, в том числе для multipart PDF; потоковые PDF-ответы не читаются целиком в память. Запрос с известным Content-Length выше лимита получает 413 до отправки upstream. При chunked-переполнении Gateway прекращает передачу и отвечает 413, если upstream читает тело до конца.

## Конфигурация и запуск

Все три upstream URL обязательны. Это фиксированные `http` или `https` base URL; userinfo, query и fragment запрещены. Локальные снимки Account/dev и BI/dev обычно доступны на `localhost:18400` и `localhost:18500`; Insight-Service использует `localhost:8082`. Их Compose публикует API только на loopback хоста, поэтому standalone Compose Gateway использует `network_mode: host` и обращается к этим адресам как к локальным. Он bind-ится только на `127.0.0.1:8088`; при другом окружении поменяйте URL и адрес в `.env`.

Скопируйте `.env.example` в `.env`, затем проверьте конфигурацию или запустите только Gateway:

```sh
cp .env.example .env
docker compose config
docker compose up --build
```

Compose поднимает только Gateway на `127.0.0.1:8088`; Account, BI, Insight, PostgreSQL, Keycloak, MinIO и RabbitMQ остаются отдельными процессами. Запуск Gateway не запускает и не мигрирует upstream-сервисы. Host networking рассчитан на Linux-размещение.

Для запуска Go-процесса на хосте задайте локальные upstream origins:

```sh
ACCOUNT_URL=http://localhost:18400 \
BUSINESS_IMPACT_URL=http://localhost:18500 \
INSIGHT_URL=http://localhost:8082 \
CORS_ORIGINS=http://localhost:8080,http://localhost:5173 \
go run .
```

`LISTEN_ADDR` по умолчанию в примере — `127.0.0.1:8088`. Браузерные origin перечисляются в `CORS_ORIGINS` через запятую и сравниваются точно; `*` запрещён. Gateway не включает `Access-Control-Allow-Credentials`. Допустимые request headers: `Authorization`, `Content-Type`, `Idempotency-Key`, `X-Request-ID`. В ответе браузеру доступны `Content-Disposition`, `ETag`, `X-Request-ID` и `X-Conversation-ID`.

Время установления соединения — `CONNECT_TIMEOUT` (5s по умолчанию); `ACCOUNT_TIMEOUT` и `BUSINESS_IMPACT_TIMEOUT` — 60s, `INSIGHT_TIMEOUT` — 210s. Per-service timeout ограничивает запрос целиком и задаёт верхний предел ожидания response headers. `READ_HEADER_TIMEOUT`, `READ_TIMEOUT` и `IDLE_TIMEOUT` настраивают HTTP-сервер Gateway.

## Health, readiness и документация

- `GET /healthz` проверяет только процесс Gateway.
- `GET /readyz` с тайм-аутом до 2 секунд на upstream проверяет 2xx от Account `/api/account-service/ready`, BI `/ready` и Insight `/readyz`. Account проверяет БД и marker загрузки fixtures, BI — БД, Insight — доступность BI и ML. Это более сильная проверка зависимостей, но она не подтверждает авторизацию или полный пользовательский сценарий.
- `GET /docs` — каталог ссылок на downstream Swagger/ReDoc.
- Account Swagger, ReDoc и OpenAPI идут в upstream без изменения путей и схемы.
- Для BI и Insight Gateway отдаёт Swagger/ReDoc UI, направленный на их `/openapi.json`. В успешной OpenAPI-схеме меняется только `servers` на внешний префикс Gateway; `paths` сохраняются. Преобразование ограничено 8 MiB. Ошибка upstream сохраняет свой HTTP статус; повреждённая или слишком большая успешная схема даёт 502.

Swagger/ReDoc UI использует CDN `cdn.jsdelivr.net`; для открытия UI браузеру нужен доступ к этому домену. OpenAPI JSON запрашивается с самого Gateway.

Заголовок `Location` переписывается только если он указывает на настроенный upstream; для BI/Insight к внутреннему пути добавляется внешний префикс. Внешние абсолютные redirect URL остаются внешними.

## Проверки

```sh
go test ./...
go test -race ./...
go build ./...
docker compose config
SMOKE_DATABASE_URL=postgres://smoke@127.0.0.1:5432/gateway_smoke?sslmode=disable \
SMOKE_GOMODCACHE="$(go env GOMODCACHE)" \
python3 scripts/local_smoke.py
```

`scripts/local_smoke.py` требует Go, соседний checkout Insight-Service, `SMOKE_DATABASE_URL` с изолированной disposable PostgreSQL test database на loopback и `SMOKE_GOMODCACHE` с заранее заполненным Go module cache. Для подготовки зависимостей выполните `go mod download` в checkout Insight-Service, затем укажите путь к соответствующему module cache. Smoke собирает сервисы офлайн (`GOPROXY=off`, `GOSUMDB=off`) и сам не скачивает внешние модули. Без `SMOKE_DATABASE_URL` или `SMOKE_GOMODCACHE` он завершается с объяснением prerequisite; БД и cache по умолчанию не выбираются. Database URL передаётся только процессу Insight как `DATABASE_URL`; URL и пароль не выводятся. Скрипт собирает и запускает оба сервиса, затем проверяет Gateway-маршруты, synthetic-only Account/BI/ML вызовы, сохранение истории и replay идемпотентного запроса после реального перезапуска процесса Insight. Он не обращается к Keycloak, production services или model providers. Обычные Go-тесты тоже используют синтетические upstream; ни один из этих прогонов не является приёмкой интеграционного окружения.

## Зафиксированные исходные снимки для handoff

- [Account-Service/dev](https://github.com/Alfa-future-hack-okoAI/Account-Service/tree/7c7029f99672eed18a769c41767b0188a6e4a1fd) — `7c7029f99672eed18a769c41767b0188a6e4a1fd`.
- [Business-Impact-Service/dev](https://github.com/Alfa-future-hack-okoAI/Business-Impact-Service/tree/61ce33967a5f648241e6b2a884bbe40053e55b53) — `61ce33967a5f648241e6b2a884bbe40053e55b53`.
- [ml/dev](https://github.com/Alfa-future-hack-okoAI/ml/tree/78619631103fc668a982c78e2a3ab540e2dd2c84) — `78619631103fc668a982c78e2a3ab540e2dd2c84`.
- [ml/polish](https://github.com/Alfa-future-hack-okoAI/ml/tree/7d966a2fe3ece604da9d4b3645031f196abe9b3e) — `7d966a2fe3ece604da9d4b3645031f196abe9b3e`.
- [product/main](https://github.com/Alfa-future-hack-okoAI/product/tree/7669086ec956337c46705e8a3af2234dd1673dc6) — `7669086ec956337c46705e8a3af2234dd1673dc6`.
- [product/polish](https://github.com/Alfa-future-hack-okoAI/product/tree/2b0efda81a0fcb35c72d25d0d7f0929cc0aeb889) — `2b0efda81a0fcb35c72d25d0d7f0929cc0aeb889`.

UI/API endpoint handoff and source file links are in [FRONTEND_HANDOFF.md](FRONTEND_HANDOFF.md).
