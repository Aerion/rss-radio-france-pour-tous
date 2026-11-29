package mobilefeed

import (
	"context"
	"time"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/rfbudget"
	"github.com/jackc/pgx/v5"
)

type episodeRow struct {
	id, guid, preferred string
	details             mobileprovider.Episode
	checked             *time.Time
	missingChecks       int
}

// Load the requested positions in app order, excluding entries already present
// in an earlier valid page. A published identity can exist without details.
func (e *Engine) episodeRows(ctx context.Context, k pageKey, ids []string) ([]episodeRow, error) {
	rows, err := e.pool.Query(ctx, `SELECT m.id,coalesce(i.guid,m.id),coalesce(i.enclosure_url,''),
 coalesce(e.details,'{}'::jsonb),e.checked_at,coalesce(e.missing_checks,0) FROM unnest($3::text[]) WITH ORDINALITY m(id,ord)
 LEFT JOIN mobile_episode e ON e.episode_id=m.id LEFT JOIN mobile_identity i ON i.episode_id=m.id
 WHERE NOT EXISTS(SELECT FROM mobile_page p WHERE p.show_id=$1 AND p.page<$2 AND p.list_valid AND p.ids && $3 AND m.id=ANY(p.ids))
 ORDER BY m.ord`, k.id, k.page, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (episodeRow, error) {
		var r episodeRow
		err := row.Scan(&r.id, &r.guid, &r.preferred, &r.details, &r.checked, &r.missingChecks)
		return r, err
	})
}

func (r episodeRow) recheck() time.Time {
	if r.checked == nil {
		return time.Time{}
	}
	if !r.details.DescriptionRetryAt.IsZero() {
		return r.details.DescriptionRetryAt
	}
	if r.details.URL != "" {
		return time.Time{}
	}
	if r.details.Published.After(*r.checked) {
		return r.details.Published
	}
	interval := time.Hour
	if !r.details.Published.IsZero() && r.checked.Sub(r.details.Published) >= 30*24*time.Hour {
		switch {
		case r.missingChecks >= 3:
			interval = 7 * 24 * time.Hour
		case r.missingChecks == 2:
			interval = 24 * time.Hour
		}
	}
	return r.checked.Add(jitter("missing/"+r.id, interval, interval/10))
}
func (r episodeRow) due(now time.Time) bool {
	due := r.recheck()
	return r.checked == nil || (!due.IsZero() && !due.After(now))
}

func (e *Engine) fill(ctx context.Context, r episodeRow, deferDescription bool) (episodeRow, error) {
	v, err, _ := e.episodes.Do(r.id, func() (any, error) {
		lookup := mobileprovider.WithPreferredURL(ctx, r.preferred)
		if r.checked != nil && r.details.URL == "" {
			lookup = rfbudget.MissingAudioRecheck(lookup)
		}
		ep, err := e.api.LookupEpisode(lookup, r.id, r.details, deferDescription)
		if err != nil {
			return nil, err
		}
		if ep.ID != r.id {
			return nil, errIdentity
		}
		// Insert the permanent identity before a cold preview can expose this item.
		// Prefer any GUID captured from a previous feed. New identities use the
		// expression ID, including archives for which no historical evidence exists.
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback(ctx)
		if ep.URL != "" {
			// A known historical recording may outlive the page that published its GUID.
			if r.preferred == "" && r.guid == ep.ID && !ep.Published.After(time.Date(2022, 9, 12, 0, 0, 0, 0, time.UTC)) {
				err = tx.QueryRow(ctx, `SELECT coalesce((SELECT a.manifestation_id FROM mobile_alias a
      LEFT JOIN manifestation_cache m USING(manifestation_id) WHERE a.episode_id=$1
      AND (m.principal OR a.legacy_default OR m.url=$2) ORDER BY coalesce(m.principal,false) DESC,
      a.legacy_default DESC,coalesce(m.url=$2,false) DESC,a.manifestation_id LIMIT 1),$1)`, ep.ID, ep.URL).Scan(&r.guid)
				if err != nil {
					return nil, err
				}
			}
			err = tx.QueryRow(ctx, `INSERT INTO mobile_identity(episode_id,guid,published,enclosure_url) VALUES($1,$3,true,$2)
    ON CONFLICT(episode_id) DO UPDATE SET published=true,enclosure_url=excluded.enclosure_url RETURNING guid`, r.id, ep.URL, r.guid).Scan(&r.guid)
			if err != nil {
				return nil, err
			}
		}
		var checked time.Time
		missing := 0
		if ep.URL == "" {
			missing = 1
		}
		err = tx.QueryRow(ctx, `INSERT INTO mobile_episode(episode_id,details,checked_at,missing_checks)
 VALUES($1,$2,clock_timestamp(),$3)
 ON CONFLICT(episode_id) DO UPDATE SET details=excluded.details,checked_at=excluded.checked_at,
 missing_checks=CASE WHEN excluded.missing_checks=0 THEN 0 WHEN coalesce(mobile_episode.details->>'URL','')<>'' THEN 1
 ELSE least(3,greatest(1,mobile_episode.missing_checks)+1) END
 RETURNING checked_at,missing_checks`, r.id, ep, missing).Scan(&checked, &r.missingChecks)
		if err != nil {
			return nil, err
		}
		if err = tx.Commit(ctx); err != nil {
			return nil, err
		}
		if r.checked != nil && r.details.URL == "" {
			outcome := "audio_still_missing"
			if ep.URL != "" {
				outcome = "missing_audio_recovered"
				if e.obs != nil && !r.details.Published.IsZero() && !r.details.Published.After(*r.checked) {
					e.obs.ObserveAudioRecoveryInterval(ctx, checked.Sub(*r.checked))
				}
			}
			e.event(ctx, outcome, 1)
		}
		r.checked = &checked
		r.details = ep
		return r, nil
	})
	if err != nil {
		return r, err
	}
	return v.(episodeRow), nil
}

func itemsFrom(showID string, rows []episodeRow) ([]item, *time.Time) {
	var items []item
	var earliest *time.Time
	for _, r := range rows {
		if r.checked == nil || excludedEdition(showID, r.details) {
			continue
		}
		if r.details.URL != "" {
			items = append(items, makeItem(r.details, r.guid))
		}
		if due := r.recheck(); !due.IsZero() && (earliest == nil || due.Before(*earliest)) {
			earliest = &due
		}
	}
	return items, earliest
}

// Older catalogue builds could leave playable details without sealing an identity.
func (e *Engine) sealCached(ctx context.Context, rows []episodeRow) error {
	var ids, guids, urls []string
	for _, r := range rows {
		if r.details.URL != "" && r.preferred == "" {
			ids = append(ids, r.id)
			guids = append(guids, r.guid)
			urls = append(urls, r.details.URL)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	claimed, err := e.pool.Query(ctx, `INSERT INTO mobile_identity(episode_id,guid,published,enclosure_url)
 SELECT id,guid,true,url FROM unnest($1::text[],$2::text[],$3::text[]) x(id,guid,url) ORDER BY id
 ON CONFLICT(episode_id) DO UPDATE SET published=true,
 enclosure_url=coalesce(nullif(mobile_identity.enclosure_url,''),excluded.enclosure_url)
 RETURNING episode_id,guid`, ids, guids, urls)
	if err != nil {
		return err
	}
	defer claimed.Close()
	// Render the committed identity even when a concurrent refresh or a shared
	// historical recording changed the candidate selected by episodeRows.
	assigned := make(map[string]string, len(ids))
	for claimed.Next() {
		var id, guid string
		if err := claimed.Scan(&id, &guid); err != nil {
			return err
		}
		assigned[id] = guid
	}
	if err := claimed.Err(); err != nil {
		return err
	}
	for i := range rows {
		if guid, ok := assigned[rows[i].id]; ok {
			rows[i].guid = guid
		}
	}
	return nil
}
