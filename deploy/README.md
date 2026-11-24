# Стенд аренды самокатов

Из корня репозитория запустите Docker Compose.

```sh
docker compose -f deploy/compose.yaml up -d --build
curl http://localhost:8080/ready
curl http://localhost:8081/ready
```

PostgreSQL использует постоянный том. `migrate-rental` готовит базу аренды до старта API и воркера. `migrate-payments` готовит платёжную базу отдельно и повторяет миграцию при сбое. Для каждой базы свой пользователь и таблица `schema_migrations`. При сбое `payments` API и информационные заглушки могут запуститься, а `/ready` заглушек вернёт `503` до готовности платёжной схемы. Для остановки с сохранением данных выполните `docker compose -f deploy/compose.yaml down`.

| Сервис | Адрес по умолчанию | Переменная порта |
|---|---|---|
| API | `http://localhost:8080` | `API_PORT` |
| Заглушки | `http://localhost:8081` | `STUBS_PORT` |
| Prometheus | `http://localhost:9090` | `PROMETHEUS_PORT` |
| Grafana | `http://localhost:3000/d/rental` | `GRAFANA_PORT` |

Порты опубликованы на `127.0.0.1`. Prometheus опрашивает API и воркер каждые 5 секунд. В Grafana доступен дашборд «Аренда самокатов». Он показывает запросы, задержки, ошибки, кэш, состояние очереди и ожидания в PostgreSQL.

Для сборки нужен доступ к Docker Hub и прокси Go-модулей. Другой прокси можно передать через `docker compose -f deploy/compose.yaml build --build-arg GOPROXY=<url> api`. Если образ `scooter-rental:local` уже собран, для запуска достаточно `up -d --no-build`.

## Управление сбоями

`POST /admin/faults` меняет правила для одного источника. Поле `source` принимает `scooters`, `tariff-zones`, `users`, `configs` или `payments`. `delay_ms` задаёт задержку от 0 до 10 000 мс. `error_rate` задаёт вероятность ошибки от 0 до 1. Пропущенные поля задержки и вероятности сбрасываются в ноль.

```sh
curl -X POST http://localhost:8081/admin/faults \
  -H 'Content-Type: application/json' \
  -d '{"source":"payments","error_rate":1,"mode":"lose_reply_after_commit","operation":"SETTLE"}'
```

У `payments` есть два режима. `before_execution` возвращает `503 NOT_EXECUTED`, а `lose_reply_after_commit` закрывает соединение после фиксации результата в БД. `operation` ограничивает правило `HOLD` или `SETTLE`. При отсутствии `mode` используется `before_execution`, при отсутствии `operation` правило действует на обе операции. Чтобы сбросить платежи, отправьте `{"source":"payments"}`. Перезапуск `stubs` очищает настройки сбоев. Результаты проведённых операций лежат в PostgreSQL.

## k6

Штатный и удвоенный прогоны начинают 10 и 20 поездок/с. Каждая поездка длится 60 секунд и включает 100 просмотров. Пороги проверяются с 60-й секунды до конца подачи новых поездок. После финиша последней поездки `load-test` ждёт оплату всех заказов этого `RUN_ID` и сверяет их с квитанциями `SETTLE` и балансами. Прогон завершается ошибкой при незавершённом платеже или расхождении. Сводка k6 сохраняется в `deploy/results/<RUN_ID>.json`.

```sh
docker compose -f deploy/compose.yaml run --build --rm -e RUN_ID=normal-01 load-test
docker compose -f deploy/compose.yaml run --rm -e RUN_ID=double-01 -e TRIPS_PER_SECOND=20 load-test
```

Используйте новый `RUN_ID` для каждого повторного прогона на сохранённой базе. Сверка ждёт оплату до 30 секунд, время можно задать через `LOAD_AUDIT_TIMEOUT`. Перед каждым сценарием ниже перезапустите `api` и дождитесь `200` от `/ready`. Сценарий отказа `configs` ждёт очередного обновления настроек самим API.

```sh
docker compose -f deploy/compose.yaml restart api
docker compose -f deploy/compose.yaml run --rm k6 run --summary-export=/results/cold.json /scripts/cold-cache.js

docker compose -f deploy/compose.yaml restart api
docker compose -f deploy/compose.yaml run --rm k6 run --summary-export=/results/faults.json /scripts/faults.js
```

Результаты последнего прогона описаны в [отчёте о тестировании](../docs/testing-report.md).

### Задержка платежей

При 10 поездках/с стационарный поток составляет 20 операций `HOLD` и `SETTLE` в секунду. Для замера с задержкой провайдера поднимите два воркера и задайте задержку независимо от ошибок.

```sh
docker compose -f deploy/compose.yaml up -d --scale worker=2 worker
curl -X POST http://localhost:8081/admin/faults \
  -H 'Content-Type: application/json' \
  -d '{"source":"payments","delay_ms":500}'
docker compose -f deploy/compose.yaml run --rm -e RUN_ID=delay-500 -e LOAD_AUDIT_TIMEOUT=60s load-test
curl -X POST http://localhost:8081/admin/faults \
  -H 'Content-Type: application/json' -d '{"source":"payments"}'
```

Сравните рост и время опустошения очереди при 6 и 8 одновременных запросах на воркер после появления настройки параллелизма в части 3. Сейчас у двух воркеров по четыре запроса. При задержке 500 мс их верхняя пропускная способность без учёта БД и сети — 16 операций/с.
