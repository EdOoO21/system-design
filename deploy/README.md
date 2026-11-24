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

Порты опубликованы на `127.0.0.1`. Prometheus получает адреса API и воркеров из DNS Docker Compose и опрашивает каждый экземпляр раз в 5 секунд. Запросы `up{job="rental-api"}` и `up{job="rental-worker"}` показывают результаты по метке `instance`. В Grafana доступен дашборд «Аренда самокатов». Он показывает запросы, задержки, ошибки, кэш, состояние очереди и ожидания в PostgreSQL.

`/ready` API проверяет схему `rental`, включая уникальный индекс активных заказов по самокату, и возвращает `503` при его отсутствии.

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

## Три реплики API

Дополнительный Compose-файл публикует порт API через HAProxy. Сам HAProxy находит реплики по DNS и направляет трафик на те, у которых `/ready` возвращает `200`.

```sh
docker compose -f deploy/compose.yaml -f deploy/compose.replicas.yaml up -d --build --scale api=3
```

При трёх готовых репликах запрос `up{job="rental-api"}` должен вернуть три серии со значением `1`. Сохраните ID существующего заказа и владельца в переменных `ORDER_ID` и `USER_ID`. В другом терминале определите слот HAProxy по первому шагу ниже, затем запустите чтение заказа через балансировщик. Сценарий подаёт 1000 запросов/с в течение 30 секунд.

```sh
docker compose -f deploy/compose.yaml -f deploy/compose.replicas.yaml run --rm \
  -e "ORDER_ID=$ORDER_ID" -e "USER_ID=$USER_ID" k6 run /scripts/order-reads.js
```

1. Во втором терминале выполните `show servers state rental_api` через управляющий порт HAProxy. По IP сопоставьте слот `api1`, `api2` или `api3` с нужным контейнером с помощью `docker inspect`.
2. Выполните `set server rental_api/api1 state drain`, подставив нужный слот. Дождитесь состояния `DRAIN` и нуля в столбце `scur` у этой реплики в выводе `show stat`.
3. Остановите выбранный контейнер командой `docker stop <container>`. k6 должен завершить чтения без ошибок, а Prometheus должен показать две оставшиеся цели `UP`.

Пример запроса к управляющему порту внутри контейнера.

```sh
docker compose -f deploy/compose.yaml -f deploy/compose.replicas.yaml exec -T load-balancer \
  sh -c 'printf "%s\n" "show servers state rental_api" quit | nc -w 3 127.0.0.1 9999'
```

Чтобы вернуть реплику, запустите её контейнер, сопоставьте его IP со слотом HAProxy и выполните для этого слота `set server rental_api/api1 state ready`.

## Автоматическое переключение PostgreSQL

На кластерном стенде из ADR разместите основной PostgreSQL и реплики на разных узлах. До проверки дождитесь синхронизации и сохраните идентификаторы оплаченных заказов, квитанции `SETTLE` и балансы тестовых пользователей.

1. Запустите штатный сценарий k6 с отдельной машины и отключите узел с основным PostgreSQL. Дождитесь, пока платформа сама выберет новый основной экземпляр на другом узле.
2. Через прежние адреса баз `rental` и `payments` проверьте `pg_is_in_recovery() = false` и восстановление записи. Зафиксируйте время от отключения до первой успешной записи. При возврате прежнего основного экземпляра проверьте, что он не принимает запись как основной.
3. Сверьте заказы и платежи до и после переключения. Для каждого подтверждённого `SETTLE` должна сохраниться одна квитанция и одно списание. После восстановления повторите штатный прогон и сравните задержки, долю ошибок и платёжную очередь с критериями ADR.

## Задержка платежей

При 10 поездках/с в очередь поступает в среднем 20 операций `HOLD` и `SETTLE` в секунду. Один воркер по умолчанию обрабатывает до 8 операций одновременно. Чтобы задать другое значение через `WORKER_CONCURRENCY`, подключите `deploy/compose.worker.yaml` вместе с основным Compose-файлом.

На двух воркерах при задержке провайдера 500 мс и вероятности потери ответа 5% завершалось 20,06 операции/с. Все 900 поездок прошли сверку сумм, квитанций и балансов. [Команды запуска и сравнение 6 и 8 обработчиков](../README.md#параллелизм-платежей)
