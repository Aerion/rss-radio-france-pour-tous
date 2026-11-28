-- +goose Up
SET LOCAL lock_timeout = '5s';
-- Only pages containing scheduled or unavailable episodes have an earlier deadline.
ALTER TABLE mobile_page ADD COLUMN episode_recheck_at timestamptz;
-- +goose Down
ALTER TABLE mobile_page DROP COLUMN episode_recheck_at;
