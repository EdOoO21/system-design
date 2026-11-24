#!/usr/bin/env bash
# Runs against a fresh PostgreSQL instance; never connects to existing databases.
set -euo pipefail
cd "$(dirname "$0")/.."
password=$(uuidgen)
container=$(docker run --rm -d -e POSTGRES_PASSWORD="$password" -p 127.0.0.1::5432 postgres:17.9-bookworm)
trap 'docker stop "$container" >/dev/null' EXIT
port=$(docker port "$container" 5432/tcp | cut -d: -f2)
for _ in {1..60}; do
    if docker exec "$container" pg_isready -h 127.0.0.1 -U postgres >/dev/null; then break; fi
    sleep 1
done
# Different owners and no PUBLIC connect privileges between the two databases.
docker exec -i "$container" psql -v ON_ERROR_STOP=1 -U postgres -v pw="$password" <<'SQL'
CREATE ROLE rental LOGIN PASSWORD :'pw';
CREATE ROLE payments LOGIN PASSWORD :'pw';
CREATE DATABASE rental OWNER rental;
CREATE DATABASE payments OWNER payments;
REVOKE CONNECT ON DATABASE rental FROM PUBLIC;
REVOKE CONNECT ON DATABASE payments FROM PUBLIC;
SQL
export RENTAL_TEST_URL="postgres://rental:$password@127.0.0.1:$port/rental?sslmode=disable"
export PAYMENTS_TEST_URL="postgres://payments:$password@127.0.0.1:$port/payments?sslmode=disable"
go test -race -count=1 -tags=integration ./...
