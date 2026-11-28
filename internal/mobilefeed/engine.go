// Package mobilefeed serves last-complete RSS pages and lazily refreshes them from the app catalogue.
package mobilefeed

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"sync"
	"time"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

type Provider interface {
	Show(context.Context, string) (mobileprovider.Show, error)
	Page(context.Context, string, string) (mobileprovider.Page, error)
	LookupEpisode(context.Context, string, mobileprovider.Episode, bool) (mobileprovider.Episode, error)
}
type Observer interface {
	ObserveCatalogueEvent(context.Context, string, int)
	ObserveFeedAge(context.Context, time.Duration)
	ObserveFirstFeedReady(context.Context, time.Duration)
	ObserveFirstPlayable(context.Context, time.Duration)
	ObserveAudioRecoveryInterval(context.Context, time.Duration)
	ObserveRefresh(context.Context, string, int, time.Duration)
}
type pageKey struct {
	id   string
	page int
}
type Result struct{ Body, Title, State string }

var ErrBusy = errors.New("feed temporarily unavailable")
var errMore = errors.New("more catalogue work queued")
var errIdentity = errors.New("episode identity mismatch")

type Engine struct {
	lifecycle context.Context
	pool      *pgxpool.Pool
	api       Provider
	base      string
	ttl       time.Duration
	obs       Observer
	episodes  singleflight.Group
	mu        sync.Mutex
	jobs      map[pageKey]*job
	pending   []*job
	active    map[string]bool
	wake      chan struct{}
	workers   sync.WaitGroup
}

func New(ctx context.Context, pool *pgxpool.Pool, api Provider, base string, ttl time.Duration, obs Observer) *Engine {
	e := &Engine{lifecycle: ctx, pool: pool, api: api, base: base, ttl: ttl, obs: obs, jobs: make(map[pageKey]*job), active: map[string]bool{}, wake: make(chan struct{})}
	for range 2 {
		e.workers.Go(func() { e.worker(ctx) })
	}
	e.workers.Go(func() { e.resume(ctx) })
	return e
}
func (e *Engine) Wait()      { e.workers.Wait() }
func hash(key string) uint64 { h := fnv.New64a(); h.Write([]byte(key)); return h.Sum64() }
func jitter(key string, base, spread time.Duration) time.Duration {
	return base - spread + time.Duration(hash(key)%uint64(2*spread+1))
}
func (e *Engine) pageTTL(k pageKey) time.Duration {
	key := k.id + "/" + strconv.Itoa(k.page)
	if k.page == 0 {
		return jitter(key, e.ttl, e.ttl/10)
	}
	return jitter(key, 7*24*time.Hour, 12*time.Hour)
}
func (e *Engine) event(ctx context.Context, name string, n int) {
	if e.obs != nil {
		e.obs.ObserveCatalogueEvent(ctx, name, n)
	}
}

func (e *Engine) saved(ctx context.Context, k pageKey) (Result, error) {
	var r Result
	var listed time.Time
	var valid bool
	err := e.pool.QueryRow(ctx, `SELECT body,title,listed_at,list_valid AND rendered_at>=listed_at
 AND (episode_recheck_at IS NULL OR episode_recheck_at>now()) FROM mobile_page WHERE show_id=$1 AND page=$2 AND body<>''`, k.id, k.page).Scan(&r.Body, &r.Title, &listed, &valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{}, nil
	}
	if err != nil {
		return Result{}, err
	}
	if k.page == 0 && e.obs != nil {
		e.obs.ObserveFeedAge(ctx, time.Since(listed))
	}
	r.State = "stale"
	if valid && time.Since(listed) < e.pageTTL(k) {
		r.State = "fresh"
	}
	return r, nil
}

func (e *Engine) Feed(ctx context.Context, id string, page int) (Result, error) {
	k := pageKey{id, page}
	r, err := e.saved(ctx, k)
	if err != nil {
		return r, err
	}
	if r.State == "fresh" {
		e.event(ctx, "cache_hit", 1)
		return r, nil
	}
	if k.page > 0 {
		var terminal int
		var at time.Time
		var show mobileprovider.Show
		err = e.pool.QueryRow(ctx, `SELECT p.page,p.listed_at,c.details FROM mobile_page p JOIN mobile_channel c USING(show_id)
   WHERE p.show_id=$1 AND p.page<$2 AND p.list_valid AND p.cursor_next='' ORDER BY p.page LIMIT 1`, id, page).Scan(&terminal, &at, &show)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Result{}, err
		}
		if err == nil {
			body, err := render(show, nil, "")
			if err != nil {
				return Result{}, err
			}
			r = Result{body, show.Title, "stale"}
			if time.Since(at) < e.pageTTL(pageKey{id, terminal}) {
				r.State = "fresh"
				e.event(ctx, "cache_hit", 1)
				return r, nil
			}
		}
	}
	e.event(ctx, "cache_miss", 1)
	if r.Body == "" {
		var missing bool
		if err = e.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM mobile_missing_show WHERE show_id=$1 AND retry_at>now())`, id).Scan(&missing); err != nil {
			return Result{}, err
		}
		if missing {
			return Result{}, mobileprovider.ErrShowMissing
		}
	}
	if k.page == 0 && r.Body == "" {
		_, err = e.pool.Exec(ctx, `INSERT INTO mobile_retry(show_id,page,retry_at,first_requested_at,last_requested_at)
 SELECT $1,0,'-infinity',clock_timestamp(),clock_timestamp() WHERE NOT EXISTS(SELECT FROM mobile_page WHERE show_id=$1 AND page=0 AND body<>'')
 ON CONFLICT(show_id,page) DO UPDATE SET first_requested_at=coalesce(mobile_retry.first_requested_at,excluded.first_requested_at),
 last_requested_at=excluded.last_requested_at WHERE mobile_retry.last_requested_at IS NULL OR mobile_retry.last_requested_at<now()-interval '1 minute'`, id)
		if err != nil {
			return Result{}, err
		}
	}
	j := e.schedule(k, r.Body == "")
	if r.Body != "" {
		e.event(ctx, "stale", 1)
		return r, nil
	}
	if j != nil {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-j.playable:
			// Allow a fast small page to finish, while releasing listeners promptly
			// when a slow sibling is holding up an otherwise playable cold feed.
			grace := time.NewTimer(100 * time.Millisecond)
			defer grace.Stop()
			select {
			case <-j.done:
				if j.err == nil {
					return j.result, nil
				}
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case <-grace.C:
			case <-timer.C:
			}
		case <-j.done:
			if j.err == nil {
				return j.result, nil
			}
			if errors.Is(j.err, mobileprovider.ErrShowMissing) {
				return Result{}, j.err
			}
		case <-timer.C:
		}
	}
	return e.preview(ctx, k)
}

func (e *Engine) preview(ctx context.Context, k pageKey) (Result, error) {
	// A worker may have finished while this request was waiting for admission.
	if r, err := e.saved(ctx, k); err != nil || r.Body != "" {
		return r, err
	}
	var show mobileprovider.Show
	var ids []string
	var next string
	err := e.pool.QueryRow(ctx, `SELECT coalesce(c.details,jsonb_build_object('Title',s.title,'Link',$3::text)),coalesce(p.ids,'{}'),coalesce(p.cursor_next,'')
 FROM (VALUES($1::text)) v(id) LEFT JOIN mobile_channel c ON c.show_id=v.id
 LEFT JOIN shows s ON s.show_id=v.id LEFT JOIN mobile_page p ON p.show_id=v.id AND p.page=$2 AND p.list_valid
 WHERE c.show_id IS NOT NULL OR s.show_id IS NOT NULL`, k.id, k.page, e.base+"/rss/"+k.id).Scan(&show, &ids, &next)
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{}, ErrBusy
	}
	if err != nil {
		return Result{}, err
	}
	rows, err := e.episodeRows(ctx, k, ids)
	if err != nil {
		return Result{}, err
	}
	if err = e.sealCached(ctx, rows); err != nil {
		return Result{}, err
	}
	items, _ := itemsFrom(k.id, rows)
	show.Description = "Ce flux est en cours de préparation. Actualisez-le dans une minute.\n\n" + show.Description
	if len(items) == 0 {
		e.event(ctx, "empty_preview", 1)
	} else if k.page == 0 {
		e.recordFirstPlayable(ctx, k.id)
	}
	body, err := render(show, items, e.nextLink(k, next))
	return Result{body, show.Title, "building"}, err
}

func (e *Engine) nextLink(k pageKey, cursor string) string {
	if cursor == "" {
		return ""
	}
	return fmt.Sprintf("%s/rss/%s?page=%d", e.base, k.id, k.page+1)
}

func (e *Engine) build(ctx context.Context, j *job) (Result, error) {
	k := j.key
	show, err := e.channel(ctx, k.id)
	if err != nil {
		return Result{}, err
	}
	list, end, err := e.listing(ctx, k, show)
	if err != nil {
		return Result{}, err
	}
	if end {
		body, err := render(show, nil, "")
		return Result{body, show.Title, "fresh"}, err
	}
	rows, err := e.episodeRows(ctx, k, list.IDs)
	if err != nil {
		return Result{}, err
	}
	var missing []int
	for i, r := range rows {
		if excludedEdition(k.id, r.details) {
			continue
		}
		if r.details.URL != "" {
			e.markPlayable(ctx, j)
		}
		if !j.failed[r.id] && r.due(time.Now()) {
			missing = append(missing, i)
		}
	}
	// Each worker resolves at most five entries per queue turn. Independent
	// network waits overlap, with every call still admitted by the shared limiter.
	batch := missing[:min(5, len(missing))]
	batchErrors := make([]error, len(batch))
	var lookups errgroup.Group
	lookups.SetLimit(3)
	for pos, i := range batch {
		lookups.Go(func() error {
			row, err := e.fill(ctx, rows[i], j.firstHead)
			if err != nil {
				batchErrors[pos] = err
				return nil
			}
			rows[i] = row
			if row.details.URL != "" && !excludedEdition(k.id, row.details) {
				e.markPlayable(ctx, j)
			}
			e.event(ctx, "episode_fetched", 1)
			return nil
		})
	}
	if err := lookups.Wait(); err != nil {
		return Result{}, err
	}
	for pos, err := range batchErrors {
		if err != nil {
			id := rows[batch[pos]].id
			j.failed[id] = true
			j.failure = fmt.Errorf("episode %s: %w", id, err)
		}
	}
	j.fetched += len(batch)
	if len(missing) > len(batch) {
		return Result{}, errMore
	}
	if j.failure != nil {
		return Result{}, j.failure
	}
	e.event(ctx, "episode_reused", max(0, len(rows)-j.fetched))
	if err = e.sealCached(ctx, rows); err != nil {
		return Result{}, err
	}
	items, earliest := itemsFrom(k.id, rows)
	body, err := render(show, items, e.nextLink(k, list.Next))
	if err != nil {
		return Result{}, err
	}
	tag, err := e.pool.Exec(ctx, `UPDATE mobile_page SET body=$4,title=$5,rendered_at=clock_timestamp(),episode_recheck_at=$6
 WHERE show_id=$1 AND page=$2 AND list_valid AND listed_at=$3`, k.id, k.page, list.at, body, show.Title, earliest)
	if err == nil && tag.RowsAffected() != 1 {
		return Result{}, errMore
	}
	return Result{body, show.Title, "fresh"}, err
}
