# system-design

## Платежи

Для проверки модуля нужны Go 1.25+ и Docker. Из корня репозитория запустите `./scripts/test-payments.sh`. Скрипт поднимет PostgreSQL 17 с отдельными базами и пользователями для rental и payments, применит миграции в тестовых схемах и запустит тесты с `-race`. Для таблиц заказов и офферов тест использует только поля, которые читает воркер. Контейнер удаляется после прогона.

На общем стенде сначала примените миграции модулей заказов и офферов, затем `migrations/rental/010_payment_operations.sql` в базе rental. В базе payments примените `migrations/payments/001_provider.sql`.

| Процесс | Запуск | Настройки |
|---|---|---|
| Платёжная часть external-stubs | `go run ./stubs/cmd/external-stubs` | `PAYMENTS_DATABASE_URL`, `STUBS_ADDR` (по умолчанию `:8081`). `GET /ready` проверяет платёжную БД. |
| Воркер | `go run ./cmd/worker` | `RENTAL_DATABASE_URL`, `PAYMENTS_URL` (адрес external-stubs), `WORKER_ADDR` (по умолчанию `:9090`). `GET /metrics` отдаёт размер и возраст очереди, число долгов и неизвестных исходов. |

Интерфейс для заказов и тип операции находятся в `internal/payments`. Обработчик заглушки подключается к общему HTTP-сервису через `stubs/payments.Service.Register`. Для тестов конструктор принимает функцию выбора сбоя. К ней можно подключить настройки общей ручки `/admin/faults`.
