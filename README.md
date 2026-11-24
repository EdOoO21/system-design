# system-design

## Платежи

Для проверки модуля нужны Go 1.25+ и Docker. Из корня репозитория запустите `./scripts/test-payments.sh`. Скрипт поднимет PostgreSQL 17 с отдельными базами и пользователями для rental и payments, применит миграции в тестовых схемах и запустит тесты с `-race`. Для таблиц заказов и офферов тест использует только поля, которые читает воркер. Контейнер удаляется после прогона.

На общем стенде сначала примените миграции модулей заказов и офферов, затем `migrations/rental/010_payment_operations.sql` в базе rental. В базе payments примените `migrations/payments/001_provider.sql`.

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
