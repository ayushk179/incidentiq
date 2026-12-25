-- +goose Up
-- The API client that created the incident (NULL for alerts and for
-- incidents created before authentication).
ALTER TABLE incidents ADD COLUMN created_by TEXT;

-- +goose Down
ALTER TABLE incidents DROP COLUMN created_by;
