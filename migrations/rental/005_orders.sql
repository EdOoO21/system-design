BEGIN;
CREATE TABLE orders (
    id uuid PRIMARY KEY,
    offer_id uuid NOT NULL UNIQUE,
    user_id text NOT NULL,
    scooter_id text NOT NULL,
    price_per_minute bigint NOT NULL CHECK (price_per_minute >= 0),
    price_unlock bigint NOT NULL CHECK (price_unlock >= 0),
    deposit bigint NOT NULL CHECK (deposit >= 0),
    status text NOT NULL CHECK (status IN ('ACTIVE', 'FINISHED', 'CANCELLED')),
    started_at timestamptz NOT NULL,
    finished_at timestamptz,
    amount bigint CHECK (amount >= 0),
    payment_status text NOT NULL DEFAULT 'PENDING'
        CHECK (payment_status IN ('PENDING', 'HELD', 'DEBT', 'PAID')),
    CHECK ((status = 'ACTIVE') = (finished_at IS NULL)),
    CHECK ((status = 'ACTIVE') = (amount IS NULL)),
    CHECK (status <> 'CANCELLED' OR amount = 0)
);
CREATE UNIQUE INDEX orders_one_active_per_scooter ON orders (scooter_id) WHERE status = 'ACTIVE';
COMMIT;
