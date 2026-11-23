# system-design

## Заказы

Запуск API — `go run ./cmd/api`. Задайте `RENTAL_DATABASE_URL` и при необходимости `API_ADDR` (по умолчанию `:8080`). В базе `rental` примените миграции офферов и `migrations/rental/005_orders.sql` до `migrations/rental/010_payment_operations.sql`.

| Метод | Запрос | Успешный ответ |
|---|---|---|
| `POST /orders/create` | `{"offer_id":"<uuid>"}` | `201` для нового заказа, `200` для повтора |
| `GET /orders/{id}` | ID заказа | `200` с текущей или итоговой суммой в копейках |
| `POST /orders/{id}/finish` | ID заказа | `200` с итоговой суммой и текущим статусом оплаты |

Для всех методов обязателен `X-User-Id`. `debt_amount` присутствует в ответе на просмотр при статусе `DEBT`. `calculated_at` для активной поездки показывает время расчёта, для завершённой совпадает с `finished_at`. Время возвращается в UTC.

`orders.OfferStore.LockForStart` принимает ID оффера и владельца и блокирует строку в транзакции заказа. SQL-адаптер ожидает `offers.id` типа `uuid`, идентификаторы `user_id` и `scooter_id`, читаемые как текст, `price_per_minute`, `price_unlock` и `deposit` типа `bigint`, а также `expires_at` типа `timestamptz`. В интеграционных тестах используется минимальная схема офферов из `internal/orders/testdata/offers.sql`. `./scripts/test-payments.sh` запускает тесты заказов и платежей на PostgreSQL.

## Платежи

Для проверки модуля нужны Go 1.25+ и Docker. Из корня репозитория запустите `./scripts/test-payments.sh`. Скрипт поднимет PostgreSQL 17 с отдельными базами и пользователями для rental и payments, применит миграции в тестовых схемах и запустит тесты с `-race`. Для таблиц заказов и офферов тест использует только поля, которые читает воркер. Контейнер удаляется после прогона.

На общем стенде сначала примените миграции модулей заказов и офферов, затем `migrations/rental/010_payment_operations.sql` в базе rental. В базе payments примените `migrations/payments/001_provider.sql`.

| Процесс | Запуск | Настройки |
|---|---|---|
| Платёжная часть external-stubs | `go run ./stubs/cmd/external-stubs` | `PAYMENTS_DATABASE_URL`, `STUBS_ADDR` (по умолчанию `:8081`). `GET /ready` проверяет платёжную БД. |
| Воркер | `go run ./cmd/worker` | `RENTAL_DATABASE_URL`, `PAYMENTS_URL` (адрес external-stubs), `WORKER_ADDR` (по умолчанию `:9090`). `GET /metrics` отдаёт размер и возраст очереди, число долгов и неизвестных исходов. |

Счётчик `rental_worker_db_pool_wait_seconds_total` показывает суммарное время ожидания соединения с PostgreSQL для запросов, которые его получили. Если за секунду соединение для сбора метрик не освободилось или SQL-запрос завершился ошибкой, `/metrics` возвращает HTTP 200 со счётчиком пула и `rental_payment_queue_metrics_available 0`. Когда очередь прочитана, значение равно 1 и в ответе есть метрики платежей.

Интерфейс для заказов и тип операции находятся в `internal/payments`. Обработчик заглушки подключается к общему HTTP-сервису через `stubs/payments.Service.Register`. Для тестов конструктор принимает функцию выбора сбоя. К ней можно подключить настройки общей ручки `/admin/faults`.
