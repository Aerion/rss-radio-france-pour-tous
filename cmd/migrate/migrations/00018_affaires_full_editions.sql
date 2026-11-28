-- +goose Up
-- Keep the last complete response available while rebuilding with the edition filter.
UPDATE mobile_page SET rendered_at = '-infinity'
WHERE show_id = '0b91efaf-26e6-11e4-907f-782bcb6744eb' AND body <> '';

-- +goose Down
SELECT 1;
