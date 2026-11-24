-- Only the columns used by payments. The full schemas belong to the orders and offers modules.
CREATE TABLE orders (id uuid PRIMARY KEY, user_id text NOT NULL, status text NOT NULL,
    payment_status text NOT NULL DEFAULT 'PENDING');
CREATE TABLE offers (id uuid PRIMARY KEY, expires_at timestamptz NOT NULL);
