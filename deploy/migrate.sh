#!/bin/sh
set -eu

psql -X -v ON_ERROR_STOP=1 -d postgres <<'SQL'
SELECT pg_advisory_lock(4001);
SELECT 'CREATE ROLE rental LOGIN PASSWORD ''rental_demo'''
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'rental')
\gexec
SELECT 'CREATE ROLE payments LOGIN PASSWORD ''payments_demo'''
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'payments')
\gexec
SELECT 'CREATE DATABASE rental OWNER rental'
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'rental')
\gexec
SELECT 'CREATE DATABASE payments OWNER payments'
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'payments')
\gexec
REVOKE CONNECT ON DATABASE rental FROM PUBLIC;
REVOKE CONNECT ON DATABASE payments FROM PUBLIC;
SQL

migrate() {
    database=$1
    password=$2
    for file in "/migrations/$database/"*.sql; do
        test -f "$file"
        {
            cat <<'SQL'
BEGIN;
SELECT pg_advisory_xact_lock(4002);
CREATE TABLE IF NOT EXISTS schema_migrations (
    filename text PRIMARY KEY,
    applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
SELECT NOT EXISTS (SELECT FROM schema_migrations WHERE filename = :'filename') AS pending
\gset
\if :pending
SQL
            # Record each migration in the same transaction as its DDL.
            sed '/^BEGIN;[[:space:]]*$/d; /^COMMIT;[[:space:]]*$/d' "$file"
            cat <<'SQL'

INSERT INTO schema_migrations (filename) VALUES (:'filename');
\endif
COMMIT;
SQL
        } | PGPASSWORD="$password" psql -X -q -v ON_ERROR_STOP=1 -v filename="${file##*/}" -U "$database" -d "$database" >/dev/null
    done
    echo "$database migrations applied"
}

migrate rental rental_demo
migrate payments payments_demo
