BEGIN;
CREATE TABLE accounts (
    user_id text PRIMARY KEY,
    balance bigint NOT NULL CHECK (balance >= 0),
    reserved bigint NOT NULL DEFAULT 0 CHECK (reserved BETWEEN 0 AND balance)
);
CREATE TABLE payment_orders (
    order_id uuid PRIMARY KEY,
    user_id text NOT NULL REFERENCES accounts(user_id),
    reserved bigint NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    closed boolean NOT NULL DEFAULT false,
    CHECK (NOT closed OR reserved = 0)
);
CREATE TABLE receipts (
    operation_id text PRIMARY KEY,
    order_id uuid NOT NULL REFERENCES payment_orders(order_id),
    amount bigint NOT NULL CHECK (amount >= 0),
    result text NOT NULL CHECK (result IN ('OK','INSUFFICIENT_FUNDS','ORDER_CLOSED'))
);
COMMIT;
