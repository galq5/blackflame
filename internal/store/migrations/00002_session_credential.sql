-- +goose Up
ALTER TABLE sessions ADD COLUMN credential_fp TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN credential_fp;
