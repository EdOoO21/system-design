# system-design

## API аренды

Запуск общего API офферов и заказов — `go run ./cmd/api`. Задайте `RENTAL_DATABASE_URL`, `SOURCES_URL` для информационных источников и при необходимости `API_ADDR` (по умолчанию `:8080`). В базе `rental` последовательно примените все миграции из `migrations/rental` (`001`, `002`, `005`, `010`). `GET /health` проверяет процесс, `GET /ready` — готовность БД для обслуживания API, `GET /metrics` отдаёт метрики офферов.

| Метод | Запрос | Успешный ответ |
|---|---|---|
| `POST /offers` | `{"scooter_id":"<id>"}` | `200` с новым оффером на 120 секунд |
| `POST /orders/create` | `{"offer_id":"<uuid>"}` | `201` для нового заказа, `200` для повтора |
| `GET /orders/{id}` | ID заказа | `200` с текущей или итоговой суммой в копейках |
| `POST /orders/{id}/finish` | ID заказа | `200` с итоговой суммой и текущим статусом оплаты |

Для всех методов обязателен `X-User-Id`. `debt_amount` присутствует в ответе на просмотр при статусе `DEBT`. `calculated_at` для активной поездки показывает время расчёта, для завершённой совпадает с `finished_at`. Время возвращается в UTC.

Запросы заказов ограничены пятью секундами. Если БД не успела выполнить запрос, API отвечает `503 DATABASE_UNAVAILABLE`. Повтор финиша после таймаута безопасен.

Заказы блокируют оффер через `offers.Store.LockForStart` и записывают `HOLD` или `SETTLE` через `payments.Queue` в транзакции заказа. Контракты информационных источников описаны в [документации офферов](docs/offers.md).

Для проверки нужны Go 1.25+ и Docker. `./scripts/test-payments.sh` поднимает временный PostgreSQL 17 с отдельными БД `rental` и `payments`. Он запускает тесты офферов, заказов и платежей с `-race`, включая сквозной сценарий от выдачи оффера до обработки `SETTLE`.

Результаты проверок собраны в [отчёте о тестировании](docs/testing-report.md).

Для запуска API, воркера, заглушек, PostgreSQL и мониторинга используйте [стенд Docker Compose](deploy/README.md).

## Платежи

Для запуска платёжной заглушки примените `migrations/payments/001_provider.sql` в базе `payments`.

| Процесс | Запуск | Настройки |
|---|---|---|
| Платёжная часть external-stubs | `go run ./stubs/cmd/external-stubs` | `PAYMENTS_DATABASE_URL`, `STUBS_ADDR` (по умолчанию `:8081`). `GET /ready` проверяет платёжную БД. |
| Воркер | `go run ./cmd/worker` | `RENTAL_DATABASE_URL`, `PAYMENTS_URL` (адрес external-stubs), `WORKER_ADDR` (по умолчанию `:9090`). `GET /metrics` отдаёт размер и возраст очереди, число долгов и неизвестных исходов. |

Счётчик `rental_worker_db_pool_wait_seconds_total` показывает суммарное время ожидания соединения с PostgreSQL для запросов, которые его получили. Если за секунду соединение для сбора метрик не освободилось или SQL-запрос завершился ошибкой, `/metrics` возвращает HTTP 200 со счётчиком пула и `rental_payment_queue_metrics_available 0`. Когда очередь прочитана, значение равно 1 и в ответе есть метрики платежей.

Интерфейс для заказов и тип операции находятся в `internal/payments`. Обработчик заглушки подключается к общему HTTP-сервису через `stubs/payments.Service.Register`. Для тестов конструктор принимает функцию выбора сбоя. К ней можно подключить настройки общей ручки `/admin/faults`.

Повторный `Enqueue` с тем же заказом, типом операции и суммой возвращает успех. Другая сумма по тому же ключу даёт `ErrAmountConflict`. Воркер вызывает `POST /payments/operations` с полями `operation_id`, `order_id`, `user_id`, `type` и `amount` в копейках. Начальный баланс в заглушке — 100 000 копеек.

### Параллелизм платежей

`WORKER_CONCURRENCY` задаёт число операций, которые один процесс воркера может одновременно отправить провайдеру. По умолчанию это 8. При значении вне диапазона 1–64 или ошибке разбора воркер завершает запуск с ошибкой. Каждый обработчик захватывает одну операцию непосредственно перед отправкой.

Для сравнения на общем стенде с веткой `infra` используйте оба Compose-файла. Запустите API и заглушки, затем установите задержку платежей 500 мс. Переключение параллелизма пересоздаёт только контейнеры воркеров.

```sh
dc() { docker compose -f deploy/compose.yaml -f deploy/compose.worker.yaml "$@"; }
dc build api load-test
dc up -d --no-build api worker migrate-payments
reset_delay() {
  curl --fail -X POST http://localhost:8081/admin/faults -H 'Content-Type: application/json' \
    -d '{"source":"payments"}'
}
(
  set -e
  for url in http://localhost:8080/ready http://localhost:8081/ready; do
    curl --fail --retry 20 --retry-connrefused --retry-delay 1 "$url"
  done
  trap reset_delay EXIT
  curl --fail -X POST http://localhost:8081/admin/faults -H 'Content-Type: application/json' \
    -d '{"source":"payments","delay_ms":500}'
  for n in 6 8; do
    WORKER_CONCURRENCY="$n" dc up -d --no-deps --scale worker=2 worker
    dc run --rm -e RUN_ID="workers-$n-$(date +%s)" -e LOAD_AUDIT_TIMEOUT=60s load-test
  done
  curl --fail -X POST http://localhost:8081/admin/faults -H 'Content-Type: application/json' \
    -d '{"source":"payments","delay_ms":500,"mode":"lose_reply_after_commit","error_rate":0.05}'
  dc run --rm -e RUN_ID="workers-8-retry-$(date +%s)" -e LOAD_AUDIT_TIMEOUT=60s load-test
)
```

24 ноября 2026 года на локальном стенде k6 запускал 10 поездок/с в течение 90 секунд. Каждая поездка длилась минуту. С 60-й по 90-ю секунду одновременно поступали `HOLD` и `SETTLE`. В этом окне примерно раз в секунду считали завершённые операции и глубину очереди (`PENDING` + `PROCESSING`) в PostgreSQL по заказам текущего прогона.

| Обработчиков на двух воркерах | Потеря ответа после фиксации | Оплачено поездок | Завершено операций/с в окне | Пик очереди в замерах | Очередь опустела после последнего финиша |
|---|---:|---:|---:|---:|---:|
| 2 × 6 | 0% | 900 | 20,03 | 12 | ≤ 1,38 с |
| 2 × 8 | 0% | 901 | 19,85 | 12 | ≤ 0,66 с |
| 2 × 8 | 5% | 900 | 20,06 | 16 | ≤ 1,22 с |

В прогоне с потерей ответов воркеры завершили 1 800 операций за 1 883 попытки. Сверка подтвердила по одной оплате на поездку, точные суммы и остатки на счетах во всех трёх прогонах. Пропущенных поездок и неожиданных ответов `5xx` не было.
