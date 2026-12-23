-- +goose Up
-- Environment-password sessions used to store an unsalted SHA-256 of the
-- password. Remove those rows so the weak hashes do not stay in the database.
DELETE FROM sessions WHERE credential_fp LIKE 'env:%';

-- +goose Down
SELECT 1;
