-- +goose Up
-- Google-only accounts have no password. Ensure the column is nullable and
-- normalize any empty-string hashes that would otherwise match weak passwords.
UPDATE users SET password_hash = NULL WHERE password_hash = '';
ALTER TABLE users ALTER COLUMN password_hash DROP NOT NULL;

-- +goose Down
UPDATE users SET password_hash = '' WHERE password_hash IS NULL;
ALTER TABLE users ALTER COLUMN password_hash SET NOT NULL;
