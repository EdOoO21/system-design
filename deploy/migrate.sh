#!/bin/sh
set -eu

database=${MIGRATION_DATABASE:?MIGRATION_DATABASE is required}
case "$database" in
    rental|payments) password="${database}_demo" ;;
    *) echo "Unknown migration database: $database" >&2; exit 1 ;;
esac

psql -X -v ON_ERROR_STOP=1 -v db="$database" -v password="$password" -d postgres <<'SQL'
SELECT pg_advisory_lock(4001);
SELECT format('CREATE ROLE %I LOGIN PASSWORD %L', :'db', :'password')
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = :'db')
\gexec
SELECT format('CREATE DATABASE %I OWNER %I', :'db', :'db')
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = :'db')
\gexec
REVOKE CONNECT ON DATABASE :"db" FROM PUBLIC;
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

migrate "$database" "$password"
