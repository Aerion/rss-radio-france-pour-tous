-- +goose Up
SET LOCAL lock_timeout = '5s';
-- Reuse complete subscription responses during the first SAPIK build. Numbered
-- archive pages have different boundaries. Existing mobile pages always win.
WITH heads AS (
  SELECT f.show_id, f.show_title, f.cached_at,
    regexp_replace(f.body,
      'https://api\.radiofrance\.fr/v1/services/embed/image/([[:alnum:]_-]+)\?preset=568x568',
      'https://api.radiofrance.fr/sapik/images/\1/568x568','g') AS body
  FROM feed_cache f
  WHERE f.page=0 AND NOT f.had_degraded AND f.earliest_expiry IS NULL
    AND NOT EXISTS (SELECT FROM mobile_page p WHERE p.show_id=f.show_id AND p.page=0)
)
INSERT INTO mobile_page(show_id,page,cursor_in,cursor_next,ids,list_valid,listed_at,body,title,rendered_at)
SELECT show_id,0,'','','{}',false,cached_at,body,show_title,cached_at FROM heads
WHERE position('<enclosure ' in body)>0 AND position('/audio/' in body)=0 AND position('/v1/' in body)=0
ON CONFLICT DO NOTHING;
-- +goose Down
-- Published pages may since have been refreshed by SAPIK.
SELECT 1;
