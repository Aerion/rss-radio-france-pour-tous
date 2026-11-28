-- +goose Up
-- The previous renderer could cache a different recording for a published
-- episode. Drop only these rendered copies. Listings and verified episode
-- details remain available for lazy repair on the next listener request.
UPDATE mobile_page p
SET body='', rendered_at=NULL
WHERE p.body<>'' AND EXISTS (
    SELECT FROM unnest(p.ids) AS member(id)
    JOIN mobile_identity i ON i.episode_id=member.id
    JOIN mobile_episode e ON e.episode_id=member.id
    WHERE i.published AND i.enclosure_url<>''
      AND e.details->>'URL'<>'' AND e.details->>'URL'<>i.enclosure_url
      AND coalesce(e.details->>'CheckedPublishedURL','')<>i.enclosure_url
);

-- +goose Down
-- Both binaries regenerate evicted RSS from the retained listings.
SELECT 1;
