-- +goose Up
SET LOCAL lock_timeout = '5s';
CREATE TABLE mobile_identity (
    episode_id text PRIMARY KEY,
    guid text NOT NULL,
    published boolean NOT NULL,
    enclosure_url text NOT NULL DEFAULT ''
);
CREATE TABLE mobile_alias (
    manifestation_id text NOT NULL,
    episode_id text NOT NULL,
    legacy_default boolean NOT NULL DEFAULT false,
    PRIMARY KEY (manifestation_id, episode_id)
);
CREATE INDEX mobile_alias_episode_idx ON mobile_alias(episode_id);
CREATE TABLE mobile_retry (
    show_id text NOT NULL,
    page int NOT NULL,
    retry_at timestamptz NOT NULL,
    PRIMARY KEY(show_id,page)
);
CREATE TABLE mobile_episode (
    episode_id text PRIMARY KEY,
    details jsonb NOT NULL,
    checked_at timestamptz NOT NULL
);
CREATE TABLE mobile_channel (
    show_id text PRIMARY KEY,
    details jsonb NOT NULL,
    checked_at timestamptz NOT NULL
);
CREATE TABLE mobile_page (
    show_id text NOT NULL,
    page int NOT NULL,
    cursor_in text NOT NULL,
    cursor_next text NOT NULL,
    ids text[] NOT NULL,
    list_valid boolean NOT NULL DEFAULT true,
    listed_at timestamptz NOT NULL,
    body text NOT NULL DEFAULT '',
    title text NOT NULL DEFAULT '',
    rendered_at timestamptz,
    PRIMARY KEY (show_id, page)
);
-- Preserve original source material for ambiguous or malformed snapshots.
-- These rows are an operator review gate before serving the affected show.
CREATE TABLE mobile_snapshot_issue (
    show_id text NOT NULL,
    page int NOT NULL,
    body text NOT NULL,
    diffusions jsonb NOT NULL,
    reason text NOT NULL,
    PRIMARY KEY(show_id,page)
);
-- +goose StatementBegin
CREATE FUNCTION snapshot_legacy_feed(source_show text, source_page int, items text, ds jsonb) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    incomplete boolean;
BEGIN
    IF ds = 'null'::jsonb THEN ds := '[]'::jsonb; END IF;
    IF jsonb_typeof(ds) <> 'array' OR NOT xml_is_well_formed_document(items) THEN
        INSERT INTO mobile_snapshot_issue VALUES(source_show,source_page,items,ds,'invalid legacy data')
        ON CONFLICT DO NOTHING;
        RETURN;
    END IF;
    INSERT INTO mobile_alias
    SELECT m, d->>'id', bool_or(position=1) FROM jsonb_array_elements(ds) d
    CROSS JOIN LATERAL jsonb_array_elements_text(
        CASE WHEN jsonb_typeof(d#>'{relationships,manifestations}') = 'array'
             THEN d#>'{relationships,manifestations}' ELSE '[]'::jsonb END
    ) WITH ORDINALITY AS members(m,position)
    WHERE d->>'id' <> '' AND m <> '' GROUP BY 1,2 ORDER BY 1,2
    ON CONFLICT (manifestation_id,episode_id) DO UPDATE SET legacy_default=true
        WHERE excluded.legacy_default AND NOT mobile_alias.legacy_default;

    WITH rss AS MATERIALIZED (
        SELECT x.* FROM XMLTABLE('/rss/channel/item' PASSING XMLPARSE(DOCUMENT items)
            COLUMNS guid text PATH 'guid', link text PATH 'link', url text PATH 'enclosure/@url') x
    ), diff AS MATERIALIZED (
        SELECT d->>'id' id, d->>'path' path FROM jsonb_array_elements(ds) d
    ), matches AS (
        SELECT rss.guid,rss.url,diff.id,1 priority FROM rss JOIN diff ON diff.id=rss.guid
        UNION ALL
        SELECT rss.guid,rss.url,diff.id,2 FROM rss JOIN mobile_alias a ON a.manifestation_id=rss.guid
            JOIN diff ON diff.id=a.episode_id
        UNION ALL
        SELECT rss.guid,rss.url,diff.id,3 FROM rss JOIN diff ON diff.path=rss.link WHERE rss.link<>''
    ), ranked AS (
        SELECT *, min(priority) OVER (PARTITION BY guid) best FROM matches
    ), chosen AS MATERIALIZED (
        SELECT DISTINCT ON (id) id,guid,coalesce(url,'') url FROM ranked WHERE priority=best
      AND (priority < 3 OR guid IN (SELECT guid FROM ranked WHERE priority=best GROUP BY guid HAVING count(*)=1))
        ORDER BY id,priority,guid
    ), inserted AS (
        INSERT INTO mobile_identity(episode_id,guid,published,enclosure_url)
        SELECT id,guid,true,url FROM chosen ORDER BY id
        ON CONFLICT (episode_id) DO UPDATE SET guid=excluded.guid,published=true,enclosure_url=excluded.enclosure_url
            WHERE NOT mobile_identity.published
    ) SELECT EXISTS(SELECT FROM rss WHERE NOT EXISTS (SELECT FROM chosen WHERE chosen.guid=rss.guid))
        OR EXISTS(SELECT FROM chosen JOIN mobile_identity i ON i.episode_id=chosen.id
            WHERE i.published AND chosen.guid<>i.guid)
        INTO incomplete;

    IF incomplete THEN
        INSERT INTO mobile_snapshot_issue VALUES(source_show,source_page,items,ds,'unmatched or conflicting published GUID')
        ON CONFLICT DO NOTHING;
    END IF;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION capture_legacy_feed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_NAME='capture_legacy_previous' THEN
        PERFORM snapshot_legacy_feed(OLD.show_id,OLD.page,OLD.body,OLD.diffusions);
        IF TG_OP='DELETE' THEN RETURN OLD; END IF;
        RETURN NEW;
    END IF;
    PERFORM snapshot_legacy_feed(NEW.show_id,NEW.page,NEW.body,NEW.diffusions);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER capture_legacy_feed AFTER INSERT OR UPDATE ON feed_cache
FOR EACH ROW EXECUTE FUNCTION capture_legacy_feed();

-- While the initial snapshot is in progress, retain disappearing rows too.
CREATE TRIGGER capture_legacy_previous BEFORE UPDATE OR DELETE ON feed_cache
FOR EACH ROW EXECUTE FUNCTION capture_legacy_feed();
-- +goose StatementBegin
CREATE FUNCTION capture_legacy_alias() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='UPDATE' AND OLD.diffusion_id<>'' THEN
        INSERT INTO mobile_alias VALUES(OLD.manifestation_id,OLD.diffusion_id) ON CONFLICT DO NOTHING;
    END IF;
    IF NEW.diffusion_id<>'' THEN
        INSERT INTO mobile_alias VALUES(NEW.manifestation_id,NEW.diffusion_id) ON CONFLICT DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER capture_legacy_alias AFTER INSERT OR UPDATE OF diffusion_id ON manifestation_cache
FOR EACH ROW EXECUTE FUNCTION capture_legacy_alias();

-- +goose Down
-- Roll back the binary/flag while retaining identity history. Explicit schema
-- removal is a separate, destructive operator decision.
DROP TRIGGER capture_legacy_alias ON manifestation_cache;
DROP FUNCTION capture_legacy_alias();
DROP TRIGGER IF EXISTS capture_legacy_previous ON feed_cache;
DROP TRIGGER capture_legacy_feed ON feed_cache;
DROP FUNCTION capture_legacy_feed();
DROP FUNCTION snapshot_legacy_feed(text,int,text,jsonb);
DROP TABLE mobile_snapshot_issue, mobile_retry, mobile_page, mobile_channel, mobile_episode, mobile_alias, mobile_identity;
