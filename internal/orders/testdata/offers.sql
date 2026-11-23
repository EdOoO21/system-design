-- The columns that orders needs from the offers module.
CREATE TABLE offers (
    id uuid PRIMARY KEY,
    user_id text NOT NULL,
    scooter_id text NOT NULL,
    price_per_minute bigint NOT NULL,
    price_unlock bigint NOT NULL,
    deposit bigint NOT NULL,
    expires_at timestamptz NOT NULL
);
