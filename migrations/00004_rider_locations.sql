-- +goose Up
ALTER TABLE riders
    ADD COLUMN last_latitude DOUBLE PRECISION,
    ADD COLUMN last_longitude DOUBLE PRECISION,
    ADD COLUMN last_location_at TIMESTAMPTZ;

ALTER TABLE riders
    ADD CONSTRAINT riders_latitude_range
        CHECK (last_latitude IS NULL OR last_latitude BETWEEN -90 AND 90),
    ADD CONSTRAINT riders_longitude_range
        CHECK (last_longitude IS NULL OR last_longitude BETWEEN -180 AND 180);

CREATE INDEX idx_riders_last_location_at
    ON riders (last_location_at)
    WHERE is_active = TRUE;

-- +goose Down
DROP INDEX IF EXISTS idx_riders_last_location_at;

ALTER TABLE riders
    DROP CONSTRAINT IF EXISTS riders_latitude_range,
    DROP CONSTRAINT IF EXISTS riders_longitude_range,
    DROP COLUMN IF EXISTS last_latitude,
    DROP COLUMN IF EXISTS last_longitude,
    DROP COLUMN IF EXISTS last_location_at;