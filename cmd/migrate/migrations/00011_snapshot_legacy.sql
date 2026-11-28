-- +goose NO TRANSACTION
-- +goose Up
-- Batches release locks/WAL pressure between commits. Each insert is
-- idempotent, including rows concurrently seen by the v10 capture triggers.
-- This scan is local to the database and performs no RF network calls.
CREATE TABLE IF NOT EXISTS mobile_snapshot_progress (
    singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
    alias_after text NOT NULL DEFAULT '',
    show_after text NOT NULL DEFAULT '',
    page_after int NOT NULL DEFAULT -1
);
INSERT INTO mobile_snapshot_progress(singleton) VALUES(true) ON CONFLICT DO NOTHING;
-- +goose StatementBegin
DO $$
DECLARE
    after_id text := '';
    after_page int := -1;
    last_id text;
    entry record;
    batch_size int;
BEGIN
    SELECT alias_after INTO after_id FROM mobile_snapshot_progress WHERE singleton;
    LOOP
        SET LOCAL lock_timeout = '5s';
        WITH batch AS MATERIALIZED (
            SELECT manifestation_id, diffusion_id FROM manifestation_cache
            WHERE manifestation_id > after_id ORDER BY manifestation_id LIMIT 4000
        ), inserted AS (
            INSERT INTO mobile_alias SELECT * FROM batch WHERE diffusion_id <> ''
            ON CONFLICT DO NOTHING
        ) SELECT max(manifestation_id) INTO last_id FROM batch;
        EXIT WHEN last_id IS NULL;
        after_id := last_id;
        UPDATE mobile_snapshot_progress SET alias_after=after_id WHERE singleton;
        COMMIT;
    END LOOP;
    SELECT show_after,page_after INTO after_id,after_page FROM mobile_snapshot_progress WHERE singleton;
    LOOP
        SET LOCAL lock_timeout = '5s';
        batch_size := 0;
        FOR entry IN SELECT show_id,page,body,diffusions FROM feed_cache
            WHERE (show_id,page) > (after_id,after_page)
            ORDER BY show_id,page LIMIT 16
        LOOP
            PERFORM snapshot_legacy_feed(entry.show_id,entry.page,entry.body,entry.diffusions);
            after_id := entry.show_id;
            after_page := entry.page;
            batch_size := batch_size + 1;
        END LOOP;
        UPDATE mobile_snapshot_progress SET show_after=after_id,page_after=after_page WHERE singleton;
        COMMIT;
        EXIT WHEN batch_size < 16;
    END LOOP;
END;
$$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
    SET LOCAL lock_timeout = '5s';
    DROP TRIGGER IF EXISTS capture_legacy_previous ON feed_cache;
END;
$$;
-- +goose StatementEnd

DROP TABLE mobile_snapshot_progress;

-- +goose Down
-- Restoring dual capture allows re-running the snapshot without losing any
-- identities while legacy pages turn over. Retain all collected data.
CREATE TRIGGER capture_legacy_previous BEFORE UPDATE OR DELETE ON feed_cache
FOR EACH ROW EXECUTE FUNCTION capture_legacy_feed();
