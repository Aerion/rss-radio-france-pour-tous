-- +goose Up
SET LOCAL lock_timeout = '5s';
-- Reconsider released episodes rejected by earlier enclosure rules when a
-- listener next requests their page. Keep serving the last complete feed.
WITH missing AS (
    UPDATE mobile_episode
    SET missing_checks = 0, checked_at = least(checked_at, now() - interval '67 minutes')
    WHERE coalesce(details->>'URL', '') = '' AND details->>'Title' <> ''
      AND (details->>'Published')::timestamptz > '0001-01-02'::timestamptz
      AND (details->>'Published')::timestamptz <= now()
    RETURNING episode_id
), affected AS (
    SELECT DISTINCT p.show_id, p.page FROM mobile_page p
    CROSS JOIN LATERAL unnest(p.ids) member(id)
    JOIN missing m ON m.episode_id = member.id
    WHERE p.list_valid AND p.body <> ''
)
UPDATE mobile_page p SET episode_recheck_at = now()
FROM affected a WHERE p.show_id = a.show_id AND p.page = a.page;

-- +goose Down
-- The next successful refresh records the actual check time.
SELECT 1;
