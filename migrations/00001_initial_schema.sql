-- +goose Up

-- Users and role-specific profiles
CREATE TABLE users (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    role        TEXT NOT NULL CHECK (
        role IN ('customer', 'restaurant', 'rider', 'admin')
    ),
    name        TEXT NOT NULL,
    email       TEXT UNIQUE,
    phone       TEXT UNIQUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE customers (
    user_id     UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE restaurants (
    user_id       UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    address       JSONB NOT NULL DEFAULT '{}'::jsonb,
    latitude      DOUBLE PRECISION,
    longitude     DOUBLE PRECISION,
    is_active     BOOLEAN NOT NULL DEFAULT TRUE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (latitude IS NULL OR latitude BETWEEN -90 AND 90),
    CHECK (longitude IS NULL OR longitude BETWEEN -180 AND 180)
);

CREATE TABLE riders (
    user_id       UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    capacity      INTEGER NOT NULL DEFAULT 1 CHECK (capacity > 0),
    is_active     BOOLEAN NOT NULL DEFAULT TRUE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Orders
CREATE TABLE orders (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id         UUID NOT NULL REFERENCES customers(user_id),
    restaurant_id       UUID NOT NULL REFERENCES restaurants(user_id),
    rider_id            UUID REFERENCES riders(user_id),
    status              TEXT NOT NULL DEFAULT 'PLACED'
                        CHECK (status IN (
                            'PLACED', 'ACCEPTED', 'READY',
                            'PICKED_UP', 'DELIVERED', 'CANCELLED'
                        )),
    payment_status      TEXT NOT NULL DEFAULT 'PENDING'
                        CHECK (payment_status IN (
                            'PENDING', 'SUCCEEDED', 'FAILED', 'REFUNDED'
                        )),
    currency            CHAR(3) NOT NULL DEFAULT 'INR',
    subtotal_amount     BIGINT NOT NULL CHECK (subtotal_amount >= 0),
    delivery_fee        BIGINT NOT NULL DEFAULT 0 CHECK (delivery_fee >= 0),
    total_amount        BIGINT NOT NULL CHECK (total_amount >= 0),
    delivery_address    JSONB NOT NULL DEFAULT '{}'::jsonb,
    notes               TEXT,
    assigned_at         TIMESTAMPTZ,
    accepted_at         TIMESTAMPTZ,
    ready_at            TIMESTAMPTZ,
    picked_up_at        TIMESTAMPTZ,
    delivered_at        TIMESTAMPTZ,
    cancelled_at        TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (total_amount = subtotal_amount + delivery_fee)
);

CREATE INDEX idx_orders_customer_created
    ON orders (customer_id, created_at DESC);

CREATE INDEX idx_orders_restaurant_status
    ON orders (restaurant_id, status, created_at);

CREATE INDEX idx_orders_rider_status
    ON orders (rider_id, status)
    WHERE rider_id IS NOT NULL;

CREATE INDEX idx_orders_dispatch
    ON orders (status, created_at)
    WHERE status = 'READY' AND rider_id IS NULL;

CREATE TABLE order_items (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id        UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    item_name       TEXT NOT NULL,
    quantity        INTEGER NOT NULL CHECK (quantity > 0),
    unit_price      BIGINT NOT NULL CHECK (unit_price >= 0),
    line_total      BIGINT NOT NULL CHECK (line_total >= 0),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (line_total = quantity * unit_price)
);

CREATE INDEX idx_order_items_order ON order_items(order_id);

-- Payment attempts and webhook event deduplication
CREATE TABLE payments (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id            UUID NOT NULL REFERENCES orders(id),
    provider_payment_id TEXT UNIQUE,
    amount              BIGINT NOT NULL CHECK (amount >= 0),
    currency            CHAR(3) NOT NULL DEFAULT 'INR',
    status              TEXT NOT NULL DEFAULT 'PENDING'
                        CHECK (status IN (
                            'PENDING', 'SUCCEEDED', 'FAILED', 'REFUNDED'
                        )),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_payments_order ON payments(order_id);

CREATE TABLE payment_events (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider_event_id   TEXT NOT NULL UNIQUE,
    payment_id          UUID REFERENCES payments(id),
    order_id            UUID REFERENCES orders(id),
    event_type          TEXT NOT NULL,
    payload             JSONB NOT NULL,
    received_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Dispatch offers: one rider is offered an order at a time.
CREATE TABLE dispatch_offers (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id        UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    rider_id        UUID NOT NULL REFERENCES riders(user_id),
    status          TEXT NOT NULL DEFAULT 'OFFERED'
                    CHECK (status IN (
                        'OFFERED', 'ACCEPTED', 'REJECTED', 'EXPIRED', 'CANCELLED'
                    )),
    offered_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL,
    responded_at    TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (order_id, rider_id),
    CHECK (expires_at > offered_at)
);

CREATE UNIQUE INDEX idx_dispatch_one_open_offer_per_order
    ON dispatch_offers(order_id)
    WHERE status = 'OFFERED';

CREATE INDEX idx_dispatch_offers_rider_status
    ON dispatch_offers(rider_id, status, expires_at);

CREATE INDEX idx_dispatch_offers_expiry
    ON dispatch_offers(expires_at)
    WHERE status = 'OFFERED';

-- Idempotency for order creation
CREATE TABLE idempotency_keys (
    customer_id     UUID NOT NULL REFERENCES customers(user_id) ON DELETE CASCADE,
    idempotency_key TEXT NOT NULL,
    request_hash    TEXT NOT NULL,
    order_id        UUID REFERENCES orders(id),
    response_status INTEGER,
    response_body   JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '24 hours'),
    PRIMARY KEY (customer_id, idempotency_key)
);

CREATE INDEX idx_idempotency_expiry ON idempotency_keys(expires_at);

-- Transactional outbox: write events in the same transaction as business data.
CREATE TABLE outbox_events (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    aggregate_type  TEXT NOT NULL,
    aggregate_id    UUID NOT NULL,
    event_type      TEXT NOT NULL,
    payload         JSONB NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    available_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    processed_at    TIMESTAMPTZ,
    locked_at       TIMESTAMPTZ,
    lock_owner      TEXT,
    attempts        INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error      TEXT
);

CREATE INDEX idx_outbox_pending
    ON outbox_events(available_at, created_at)
    WHERE processed_at IS NULL;

CREATE INDEX idx_outbox_aggregate
    ON outbox_events(aggregate_type, aggregate_id, created_at);


-- +goose Down

DROP TABLE IF EXISTS outbox_events;
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS dispatch_offers;
DROP TABLE IF EXISTS payment_events;
DROP TABLE IF EXISTS payments;
DROP TABLE IF EXISTS order_items;
DROP TABLE IF EXISTS orders;
DROP TABLE IF EXISTS riders;
DROP TABLE IF EXISTS restaurants;
DROP TABLE IF EXISTS customers;
DROP TABLE IF EXISTS users;