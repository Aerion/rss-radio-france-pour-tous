-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE mobile_episode ADD COLUMN missing_checks smallint NOT NULL DEFAULT 0;
ALTER TABLE mobile_retry ADD COLUMN first_requested_at timestamptz;

-- +goose Down
ALTER TABLE mobile_retry DROP COLUMN first_requested_at;
ALTER TABLE mobile_episode DROP COLUMN missing_checks;
