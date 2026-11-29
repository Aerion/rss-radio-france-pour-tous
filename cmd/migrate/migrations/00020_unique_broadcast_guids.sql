-- +goose Up
SET LOCAL lock_timeout = '5s';
-- Keep identity writers out between the ownership decision and the unique index.
-- Existing RSS snapshots remain readable throughout the repair.
LOCK TABLE mobile_identity IN SHARE ROW EXCLUSIVE MODE;
CREATE INDEX mobile_guid_repair_lookup ON mobile_identity(guid);

CREATE TEMP TABLE mobile_guid_repair ON COMMIT DROP AS
WITH shared AS (
    SELECT guid FROM mobile_identity GROUP BY guid HAVING count(*) > 1
), ranked AS (
    SELECT i.episode_id, row_number() OVER (
        PARTITION BY i.guid ORDER BY i.published DESC, (i.episode_id = i.guid) DESC,
        (m.diffusion_id = i.episode_id) DESC NULLS LAST,
        nullif(e.details->>'Published','0001-01-01T00:00:00Z')::timestamptz NULLS LAST,
        i.episode_id
    ) AS position
    FROM shared JOIN mobile_identity i USING (guid)
    LEFT JOIN manifestation_cache m ON m.manifestation_id = i.guid
    LEFT JOIN mobile_episode e USING (episode_id)
)
SELECT episode_id FROM ranked WHERE position > 1;
ALTER TABLE mobile_guid_repair ADD PRIMARY KEY (episode_id);
ANALYZE mobile_guid_repair;

-- A legacy GUID can itself be another broadcast's episode ID. Leave its owner
-- alone and use a stable opaque RSS identifier in that exceptional case.
-- +goose StatementBegin
CREATE FUNCTION mobile_available_guid(broadcast text, candidate text, serialize boolean)
RETURNS text LANGUAGE plpgsql VOLATILE AS $$
BEGIN
    LOOP
        IF serialize THEN
            PERFORM pg_advisory_xact_lock(hashtextextended(candidate, 827114));
        END IF;
        IF NOT EXISTS (SELECT FROM mobile_identity WHERE guid=candidate AND episode_id<>broadcast) THEN
            RETURN candidate;
        END IF;
        IF candidate<>broadcast AND NOT starts_with(candidate,'rf-broadcast:') THEN
            candidate := broadcast;
        ELSE
            candidate := 'rf-broadcast:' || candidate;
        END IF;
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- The table lock already serializes this step. Avoid taking thousands of
-- transaction-level advisory locks while upgrading a populated database.
-- +goose StatementBegin
DO $$
DECLARE
    broadcast text;
BEGIN
    FOR broadcast IN SELECT episode_id FROM mobile_guid_repair ORDER BY episode_id LOOP
        UPDATE mobile_identity SET guid=mobile_available_guid(broadcast,broadcast,false)
        WHERE episode_id=broadcast;
    END LOOP;
END;
$$;
-- +goose StatementEnd
CREATE UNIQUE INDEX mobile_identity_unique_guid ON mobile_identity(guid);
DROP INDEX mobile_guid_repair_lookup;

-- Covers fresh lookups, cached previews and the existing snapshot import.
-- A concurrent claim for the same recording waits until the first one commits.
-- +goose StatementBegin
CREATE FUNCTION mobile_claim_insert_guid() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    existing text;
BEGIN
    SELECT guid INTO existing FROM mobile_identity WHERE episode_id=NEW.episode_id AND published;
    IF FOUND THEN
        NEW.guid := existing;
    ELSE
        NEW.guid := mobile_available_guid(NEW.episode_id,NEW.guid,true);
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER claim_broadcast_guid BEFORE INSERT ON mobile_identity
FOR EACH ROW EXECUTE FUNCTION mobile_claim_insert_guid();

-- Retain complete responses for stale-while-revalidate. Advance the listing
-- version so an already running render cannot overwrite the repair as fresh.
UPDATE mobile_page p SET rendered_at='-infinity', listed_at=listed_at+interval '1 microsecond'
WHERE p.body<>'' AND EXISTS (
    SELECT FROM unnest(p.ids) member(id) JOIN mobile_guid_repair r ON r.episode_id=member.id
);

-- +goose Down
-- Subscribers may already have seen the repaired IDs. Keep their assignments.
DROP TRIGGER claim_broadcast_guid ON mobile_identity;
DROP FUNCTION mobile_claim_insert_guid();
DROP FUNCTION mobile_available_guid(text,text,boolean);
DROP INDEX mobile_identity_unique_guid;
