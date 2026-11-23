BEGIN;

CREATE TABLE offers (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id text NOT NULL,
    scooter_id text NOT NULL,
    zone_id text NOT NULL,
    price_per_minute bigint NOT NULL CHECK (price_per_minute >= 0),
    price_unlock bigint NOT NULL CHECK (price_unlock >= 0),
    deposit bigint NOT NULL CHECK (deposit >= 0),
    request_key text NOT NULL,
    user_fallback boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL DEFAULT (clock_timestamp() + interval '120 seconds'),
    UNIQUE (user_id, request_key)
);

COMMIT;
