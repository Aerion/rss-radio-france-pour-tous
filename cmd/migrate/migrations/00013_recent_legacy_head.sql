-- +goose Up
-- Short-lived fallback for a cold mobile refresh. Keep the compact public
-- response separately from legacy cache freshness and archive anchor checks.
CREATE TABLE recent_legacy_head (
    show_id text PRIMARY KEY,
    body text NOT NULL,
    show_title text NOT NULL,
    cached_at timestamptz NOT NULL,
    valid_until timestamptz NOT NULL
);
CREATE INDEX recent_legacy_head_expiry ON recent_legacy_head(valid_until);

-- +goose Down
DROP TABLE recent_legacy_head;
