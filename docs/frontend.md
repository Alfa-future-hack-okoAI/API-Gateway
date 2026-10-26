# Frontend handoff через API Gateway

## Один base URL

В браузере задайте один origin Gateway, например:

```env
VITE_API_BASE_URL=http://localhost:8088
```

Для локального front dev CORS должен содержать точный origin, например `http://localhost:5173`; для product preview — `http://localhost:8080`. Для production укажите фактический frontend origin без `*`. Gateway не включает credential cookies; отправляйте Bearer token через `Authorization`.

Полный маршрут включает префикс сервиса:

```text
${VITE_API_BASE_URL}/api/account-service/...
${VITE_API_BASE_URL}/api/business-impact-service/v1/...
${VITE_API_BASE_URL}/api/insight-service/v1/...
```

Account path сохраняется. BI и Insight удаляют только внешний service prefix, поэтому `/v1` остаётся upstream-путём.

## Account-Service

Все пути ниже начинаются с `/api/account-service`. Источники зафиксированы в [Account-Service/dev `src/main.py`](https://github.com/Alfa-future-hack-okoAI/Account-Service/blob/7c7029f99672eed18a769c41767b0188a6e4a1fd/src/main.py#L35) и его [users](https://github.com/Alfa-future-hack-okoAI/Account-Service/blob/7c7029f99672eed18a769c41767b0188a6e4a1fd/src/modules/users/presentation/http/routers.py#L22), [companies](https://github.com/Alfa-future-hack-okoAI/Account-Service/blob/7c7029f99672eed18a769c41767b0188a6e4a1fd/src/modules/companies/presentation/http/routers.py#L20), [payments](https://github.com/Alfa-future-hack-okoAI/Account-Service/blob/7c7029f99672eed18a769c41767b0188a6e4a1fd/src/modules/payments/presentation/http/routers.py#L16), [documents](https://github.com/Alfa-future-hack-okoAI/Account-Service/blob/7c7029f99672eed18a769c41767b0188a6e4a1fd/src/modules/documents/presentation/http/routers.py#L30) и [AI preparation](https://github.com/Alfa-future-hack-okoAI/Account-Service/blob/7c7029f99672eed18a769c41767b0188a6e4a1fd/src/modules/ai_preparations/presentation/http/routers.py#L20) routers.

| Метод | Путь | Использование |
| --- | --- | --- |
| `POST` | `/api/account-service/auth/login` | Вход; возвращённый токен использует клиент. |
| `POST` | `/api/account-service/auth/refresh` | Обновление токена; тело и статус передаются как есть. |
| `GET` | `/api/account-service/auth/users` | Список demo-пользователей для авторизованного сценария. |
| `GET` | `/api/account-service/users/me` | Текущий пользователь. |
| `GET` | `/api/account-service/users/profile` | Совместимый hidden endpoint, исключён из OpenAPI ([router](https://github.com/Alfa-future-hack-okoAI/Account-Service/blob/7c7029f99672eed18a769c41767b0188a6e4a1fd/src/modules/users/presentation/http/routers.py#L55)). |
| `GET` | `/api/account-service/companies` | Доступные компании. |
| `GET`, `PATCH` | `/api/account-service/companies/{company_id}` | Просмотр/обновление профиля доступной компании. |
| `GET` | `/api/account-service/companies/{company_id}/context` | Бизнес-контекст компании. |
| `GET` | `/api/account-service/companies/{company_id}/payments/summary` | Сводка платежей. |
| `GET` | `/api/account-service/companies/{company_id}/counterparties` | Контрагенты. |
| `PUT` | `/api/account-service/companies/{company_id}/documents/{document_type}/{year}` | Multipart загрузка PDF; браузер должен сформировать `Content-Type` с boundary через `FormData`. |
| `GET` | `/api/account-service/companies/{company_id}/documents` | Список загруженных документов. |
| `GET` | `/api/account-service/companies/{company_id}/documents/{document_type}/{year}` | Скачивание PDF; Gateway открывает `Content-Disposition` и `ETag` браузеру. |
| `POST` | `/api/account-service/companies/{company_id}/ai-preparations` | Создать подготовку; передайте UUID в `Idempotency-Key`. |
| `GET` | `/api/account-service/companies/{company_id}/ai-preparations/{request_id}` | Получить статус подготовки. |

В снимке нет публичных `POST /companies` и регистрации произвольного пользователя: список компаний/ролей поступает из demo seed. Для документов Account применяет MinIO в upstream.

Ответ подготовки `status=ready` не является подтверждением, что Business Impact уже синхронизировал результат. Если UI показывает состояние синхронизации BI, запрашивайте его endpoint ниже отдельно.

## Business Impact

Маршруты BI объявлены с префиксом `/v1` в [routers.py снимка Business-Impact-Service/dev](https://github.com/Alfa-future-hack-okoAI/Business-Impact-Service/blob/61ce33967a5f648241e6b2a884bbe40053e55b53/src/modules/impacts/presentation/http/routers.py#L19). Gateway сохраняет query string и удаляет только `/api/business-impact-service`.

| Метод | Полный браузерный путь | Назначение |
| --- | --- | --- |
| `GET` | `/api/business-impact-service/v1/news` | Страница обработанных новостей. |
| `GET` | `/api/business-impact-service/v1/news/{news_id}` | Полная новость. |
| `GET` | `/api/business-impact-service/v1/cards/{card_id}` | Карточка влияния. |
| `GET` | `/api/business-impact-service/v1/analyses/{request_id}` | Итог анализа. |
| `GET` | `/api/business-impact-service/v1/companies/{company_id}/contexts/{context_version}` | Снимок контекста Account. |
| `GET` | `/api/business-impact-service/v1/feed?company_id=...` | Лента компании; передайте применимые query параметры `role`, `period`, `requested_by`, `page`, `page_size`, `scope`, `status`, `sort_by`. |
| `GET` | `/api/business-impact-service/v1/summary?company_id=...` | Сводка компании. |
| `GET` | `/api/business-impact-service/v1/analyses/{request_id}/sync` | Статус импорта результата из ML. |
| `POST` | `/api/business-impact-service/v1/analyses/{request_id}/sync/retry` | Повторить импорт без повторной генерации. |
| `GET` | `/api/business-impact-service/v1/companies/{company_id}/profile` | Профиль компании и рассчитанные признаки. |

Для `/feed`, `/summary`, `/cards`, `/analyses` и company paths BI самостоятельно проверяет Bearer token, audience `account-api` согласно конфигурации снимка, и membership/доступ через Account. Gateway оставляет исходный Authorization header без изменений. Не передавайте браузеру `X-Service-Key` и не пытайтесь заменить его `X-User-ID` или `X-Role`.

## Insight-Service и документация

Insight внешне доступен под `/api/insight-service/v1/...`. Gateway удаляет внешний префикс и передаёт исходный Bearer token в Insight; браузер не передаёт `X-Service-Key`, `X-User-ID` или `X-Role`. Описанный ниже persistent-conversation контракт подготовлен как локальный draft и должен пройти финальную проверку вместе с Insight-Service до публикации этого обновления. Insight не проверяет JWT подпись/JWKS и не вызывает Account или Keycloak: он передаёт Account Bearer в BI, а BI применяет свою авторизацию и membership check. Роль и доступ к компании повторно подтверждаются через BI для текущего пользователя; компания остаётся Account UUID.

| Метод | Полный браузерный путь | Вход и результат |
| --- | --- | --- |
| `POST` | `/api/insight-service/v1/conversations` | Создать разговор для `{ company_id }`; нужен UUID `Idempotency-Key`. При успехе возвращается `201`. |
| `GET` | `/api/insight-service/v1/conversations?company_id=…&limit=…&cursor=…` | Список разговоров доступного пользователя для компании с limit/cursor pagination. |
| `GET` | `/api/insight-service/v1/conversations/{id}?company_id=…` | Метаданные разговора; принадлежность проверяется для текущего пользователя, компании и BI-роли. |
| `GET` | `/api/insight-service/v1/conversations/{id}/history?company_id=…&after_sequence=…&limit=…` | Сохранённая история с cursor по последовательности. История доступна владельцу после повторной проверки BI-доступа. |
| `POST` | `/api/insight-service/v1/chat` | JSON `{ company_id, message, conversation_id?, card_id?, revision?, context_version? }`; если `conversation_id` отсутствует, Insight создаёт новый разговор. `revision` допустим только вместе с `card_id`. Возвращает поля ответа ML (`replyId`, `createdAt`, `content`, `citations`, `trace`) и `provenance`. |
| `POST` | `/api/insight-service/v1/cards/{card_id}/reanalyze` | JSON `{ company_id, revision, context_version?, instruction? }`; `card_id` — opaque ID карточки. Возвращает обновлённую native ML card и `provenance`. |

Все create/chat/reanalyze POST требуют `Authorization: Bearer …`, `Content-Type: application/json` и ровно один UUID в `Idempotency-Key`. Идемпотентность общая между инстансами Insight и сохраняется durable без 10-минутного TTL. Для сетевого повтора используйте тот же ключ и точное исходное тело; для новой операции создайте новый UUID. Insight повторно проверяет BI-доступ и выбранную карточку перед возвратом сохранённого ответа. Conversation принадлежит текущему пользователю, компании и BI-роли. Клиент выбирает conversation через JSON; ответный `X-Conversation-ID` доступен браузерному коду через CORS. Сохранённая история используется Insight для владельца, но целиком в ML не передаётся.

Для выбранной карточки Insight проверяет BI card revision и сохранённый BI context snapshot, затем сверяет native ML card и актуальный ML context перед вызовом ML. В ML отправляется исходное поле `message`, а не сериализованный BI snapshot. `provenance` показывает BI revision/context и ML card/context версии; `exact_snapshot_guaranteed` остаётся `false`, поскольку предварительные чтения не атомарны с ML вызовом.

`POST …/reanalyze` меняет только native ML card: BI revision не меняется, автоматической синхронизации результата обратно в BI нет. После обновления ML карточки повтор того же запроса с тем же ключом возвращает исходный durable ответ; новый ключ при всё ещё старой BI-ссылке на ML version может получить `409` от Insight preflight до новой мутации. Чат и reanalysis используют уже существующий ML API; Insight — persistent adapter и не является отдельным LLM provider.

Текущий Insight baseline зафиксирован на `ml/dev` `78619631103fc668a982c78e2a3ab540e2dd2c84` и передаёт в ML Account company UUID. Совместимость с `U_*`-режимом другого ML import mode не заявлена; Insight не выводит один тип идентификатора из другого.

Gateway не агрегирует Insight OpenAPI. `GET /api/insight-service/docs`, `/redoc` и `/openapi.json` дают prefix-aware документацию. Успешный OpenAPI ответ меняет только `servers` на `/api/insight-service`; `paths` сохраняют downstream `/v1/...`.

Account UI сохраняет downstream `/api/account-service/docs` и его OpenAPI пути. Для BI UI доступны `/api/business-impact-service/docs`, `/redoc` и `/openapi.json`; `paths` остаются как описаны upstream (`/v1/...`), а `servers` указывает внешний префикс `/api/business-impact-service`. UI грузит JS/CSS с `cdn.jsdelivr.net`; браузеру нужен доступ к CDN. `GET /docs` показывает каталог, `GET /healthz` проверяет liveness Gateway, а `GET /readyz` проверяет readiness upstream: Account `/api/account-service/ready`, BI `/ready`, Insight `/readyz`.

## Проверка клиентского маршрута без реальных credentials

Поднимите синтетические upstream Gateway-тестов или используйте локально поднятые сервисы, если они уже доступны. Без живого Keycloak нельзя подтвердить выдачу токена, issuer/audience конфигурацию, fixture users и company membership. Пример refresh передаёт только placeholder:

```sh
curl -i http://localhost:8088/readyz
curl -i -X POST http://localhost:8088/api/account-service/auth/refresh \
  -H 'Content-Type: application/json' \
  -d '{"refresh_token":"<token>"}'
```

Не помещайте служебные ключи в переменные браузера. Приватные `X-Service-Key` вызовы BI должны оставаться между backend-сервисами.
