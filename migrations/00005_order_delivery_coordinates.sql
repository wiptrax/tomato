-- +goose Up
ALTER TABLE orders
    ADD COLUMN delivery_latitude NUMERIC(10, 7),
    ADD COLUMN delivery_longitude NUMERIC(10, 7);

ALTER TABLE orders
    ADD CONSTRAINT orders_delivery_coordinates_pair_check
    CHECK (
        (delivery_latitude IS NULL AND delivery_longitude IS NULL)
        OR
        (delivery_latitude IS NOT NULL AND delivery_longitude IS NOT NULL)
    );

ALTER TABLE orders
    ADD CONSTRAINT orders_delivery_latitude_check
    CHECK (
        delivery_latitude IS NULL
        OR delivery_latitude BETWEEN -90 AND 90
    );

ALTER TABLE orders
    ADD CONSTRAINT orders_delivery_longitude_check
    CHECK (
        delivery_longitude IS NULL
        OR delivery_longitude BETWEEN -180 AND 180
    );

-- +goose Down
ALTER TABLE orders
    DROP CONSTRAINT IF EXISTS orders_delivery_longitude_check;

ALTER TABLE orders
    DROP CONSTRAINT IF EXISTS orders_delivery_latitude_check;

ALTER TABLE orders
    DROP CONSTRAINT IF EXISTS orders_delivery_coordinates_pair_check;

ALTER TABLE orders
    DROP COLUMN IF EXISTS delivery_longitude;

ALTER TABLE orders
    DROP COLUMN IF EXISTS delivery_latitude;