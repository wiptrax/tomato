-- +goose Up

ALTER TABLE users
    ADD COLUMN password_hash TEXT;

-- Existing users created by seeds or fixtures may not have credentials.
-- New registrations must always provide a password hash.

CREATE UNIQUE INDEX idx_users_email_lower
    ON users (LOWER(email))
    WHERE email IS NOT NULL;


-- +goose Down

DROP INDEX IF EXISTS idx_users_email_lower;

ALTER TABLE users
    DROP COLUMN password_hash;