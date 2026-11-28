-- +goose Up
-- Reuse the editorial-only retry for playable episodes in these four heads.
-- The normal page worker serves the previous XML until the replacement is ready.
WITH heads AS (
    UPDATE mobile_page SET episode_recheck_at = now()
    WHERE page = 0 AND show_id IN (
        '0b91efaf-26e6-11e4-907f-782bcb6744eb', -- Affaires sensibles
        'beb83c10-402c-11e5-8314-005056a87c89', -- Les Pieds sur terre
        'e64bf17b-a23b-4dd7-98d9-8dfbccc45c4c', -- Cybernation
        '3957c833-0b28-4314-8427-2a1d1e103381'  -- Le code a changé
    ) RETURNING ids
)
UPDATE mobile_episode SET details = details || jsonb_build_object('DescriptionRetryAt', now())
WHERE episode_id IN (SELECT unnest(ids) FROM heads) AND coalesce(details->>'URL','') <> '';

-- +goose Down
SELECT 1;
