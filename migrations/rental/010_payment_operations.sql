BEGIN;
CREATE TABLE payment_operations (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    order_id uuid NOT NULL REFERENCES orders(id),
    type text NOT NULL CHECK (type IN ('HOLD','SETTLE')),
    amount bigint NOT NULL CHECK (amount >= 0),
    state text NOT NULL DEFAULT 'PENDING'
        CHECK (state IN ('PENDING','PROCESSING','SUCCEEDED','DECLINED','SKIPPED')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    lease_token uuid,
    lease_until timestamptz,
    possibly_sent boolean NOT NULL DEFAULT false,
    outcome_unknown boolean NOT NULL DEFAULT false,
    provider_result text,
    request_id text NOT NULL DEFAULT '',
    UNIQUE (order_id, type),
    CHECK ((state = 'PROCESSING') = (lease_token IS NOT NULL)),
    CHECK ((state = 'PROCESSING') = (lease_until IS NOT NULL))
);
CREATE INDEX payment_operations_due ON payment_operations
    (coalesce(lease_until, next_attempt_at), id) WHERE state IN ('PENDING','PROCESSING');
CREATE INDEX payment_operations_open_age ON payment_operations (created_at)
    WHERE state IN ('PENDING','PROCESSING');
CREATE INDEX orders_payment_debts ON orders (id) WHERE payment_status = 'DEBT';
CREATE INDEX offers_payment_cleanup ON offers (expires_at);
COMMIT;
