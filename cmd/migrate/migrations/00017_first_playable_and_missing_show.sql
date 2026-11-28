-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE mobile_channel ADD COLUMN retry_at timestamptz;
ALTER TABLE mobile_retry ADD COLUMN first_playable_at timestamptz,
    ADD COLUMN last_requested_at timestamptz;
CREATE INDEX mobile_pending_heads ON mobile_retry(first_requested_at)
    WHERE page=0 AND first_requested_at IS NOT NULL;
CREATE TABLE mobile_missing_show (
    show_id text PRIMARY KEY,
    retry_at timestamptz NOT NULL
);
CREATE INDEX mobile_missing_expiry ON mobile_missing_show(retry_at);

-- +goose Down
DROP TABLE mobile_missing_show;
ALTER TABLE mobile_channel DROP COLUMN retry_at;
DROP INDEX mobile_pending_heads;
ALTER TABLE mobile_retry DROP COLUMN last_requested_at, DROP COLUMN first_playable_at;
