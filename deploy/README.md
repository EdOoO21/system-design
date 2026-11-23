# Стенд аренды самокатов

Из корня репозитория запустите Docker Compose.

```sh
docker compose -f deploy/compose.yaml up -d --build --wait
```

PostgreSQL использует постоянный том. Контейнер `migrate` создаёт базы `rental` и `payments` с отдельными пользователями и применяет миграции до старта API, воркера и заглушек. Уже применённые файлы записаны в `schema_migrations`. Для остановки с сохранением данных выполните `docker compose -f deploy/compose.yaml down`.

| Сервис | Адрес по умолчанию | Переменная порта |
|---|---|---|
| API | `http://localhost:8080` | `API_PORT` |
| Заглушки | `http://localhost:8081` | `STUBS_PORT` |
| Prometheus | `http://localhost:9090` | `PROMETHEUS_PORT` |
| Grafana | `http://localhost:3000/d/rental` | `GRAFANA_PORT` |

Порты опубликованы на `127.0.0.1`. Prometheus опрашивает API и воркер каждые 5 секунд. В Grafana доступен дашборд «Аренда самокатов». Он показывает запросы, задержки, ошибки, кэш, состояние очереди и ожидания в PostgreSQL.

Для сборки нужен доступ к Docker Hub и прокси Go-модулей. Другой прокси можно передать через `docker compose -f deploy/compose.yaml build --build-arg GOPROXY=<url> api`. Если образ `scooter-rental:local` уже собран, для запуска достаточно `up -d --no-build --wait`.

## Управление сбоями

`POST /admin/faults` меняет правила для одного источника. Поле `source` принимает `scooters`, `tariff-zones`, `users`, `configs` или `payments`. `delay_ms` задаёт задержку от 0 до 10 000 мс. `error_rate` задаёт вероятность ошибки от 0 до 1. Пропущенные поля задержки и вероятности сбрасываются в ноль.

```sh
curl -X POST http://localhost:8081/admin/faults \
  -H 'Content-Type: application/json' \
  -d '{"source":"payments","error_rate":1,"mode":"lose_reply_after_commit","operation":"SETTLE"}'
```

У `payments` есть два режима. `before_execution` возвращает `503 NOT_EXECUTED`, а `lose_reply_after_commit` закрывает соединение после фиксации результата в БД. `operation` ограничивает правило `HOLD` или `SETTLE`. При отсутствии `mode` используется `before_execution`, при отсутствии `operation` правило действует на обе операции. Чтобы сбросить платежи, отправьте `{"source":"payments"}`. Перезапуск `stubs` очищает настройки сбоев. Результаты проведённых операций лежат в PostgreSQL.

## k6

Команды сохраняют сводки в `deploy/results`. Штатный и удвоенный прогоны начинают соответственно 10 и 20 поездок/с. Каждая поездка длится 60 секунд и включает 100 просмотров. Пороговые значения проверяются с 60-й секунды и до окончания подачи новых поездок. Оставшиеся поездки продолжаются до финиша.

```sh
docker compose -f deploy/compose.yaml run --rm -e RUN_ID=normal k6 run --summary-export=/results/normal.json /scripts/rental.js
docker compose -f deploy/compose.yaml run --rm -e RUN_ID=double -e TRIPS_PER_SECOND=20 k6 run --summary-export=/results/double.json /scripts/rental.js
```

Используйте новый `RUN_ID` для каждого повторного прогона на сохранённой базе. Перед сценариями ниже перезапустите `api` и дождитесь `200` от `/ready`. Для отказа тарифа и замера холодного кэша API должен стартовать с пустым кэшем.

```sh
docker compose -f deploy/compose.yaml restart api
docker compose -f deploy/compose.yaml run --rm k6 run --summary-export=/results/cold.json /scripts/cold-cache.js

docker compose -f deploy/compose.yaml restart api
docker compose -f deploy/compose.yaml run --rm k6 run --summary-export=/results/faults.json /scripts/faults.js
```

Результаты последнего прогона описаны в [отчёте о тестировании](../docs/testing-report.md).
