package mobilefeed

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/rfbudget"
	"github.com/jackc/pgx/v5"
)

type job struct {
	key       pageKey
	queued    time.Time
	firstHead bool
	done      chan struct{}
	playable  chan struct{}
	readyOnce sync.Once
	failed    map[string]bool
	failure   error
	result    Result
	err       error
	fetched   int
	ctx       context.Context
	finish    func()
}

func (e *Engine) Queue() (int, time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var age time.Duration
	for _, j := range e.jobs {
		age = max(age, time.Since(j.queued))
	}
	return len(e.pending), age
}
func (e *Engine) schedule(k pageKey, cold bool) *job {
	e.mu.Lock()
	defer e.mu.Unlock()
	if j := e.jobs[k]; j != nil {
		return j
	}
	firstHead := cold && k.page == 0
	limit := 128
	// Reserve admission for subscribers without a front page.
	if !firstHead {
		limit -= 8
	}
	if len(e.jobs) >= limit {
		e.event(context.Background(), "queue_full", 1)
		return nil
	}
	j := &job{key: k, firstHead: firstHead, done: make(chan struct{}), playable: make(chan struct{}), failed: map[string]bool{}, queued: time.Now()}
	mode := "refresh"
	if cold {
		mode = "cold"
	}
	j.ctx, j.finish = rfbudget.Refresh(e.lifecycle, e.obs, mode)
	e.jobs[k] = j
	e.enqueue(j)
	return j
}
func (e *Engine) enqueue(j *job) {
	e.pending = append(e.pending, j)
	e.signal()
}

// Wake all idle workers. They claim a runnable show under the same lock.
func (e *Engine) signal() {
	close(e.wake)
	e.wake = make(chan struct{})
}
func (e *Engine) nextJob(ctx context.Context, firstTurns int) *job {
	for ctx.Err() == nil {
		e.mu.Lock()
		index := -1
		for i, j := range e.pending {
			if e.active[j.key.id] {
				continue
			}
			if index < 0 {
				index = i
			}
			if j.firstHead == (firstTurns < 3) {
				index = i
				break
			}
		}
		if index >= 0 {
			j := e.pending[index]
			e.pending = slices.Delete(e.pending, index, index+1)
			e.active[j.key.id] = true
			e.mu.Unlock()
			return j
		}
		wake := e.wake
		e.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
	}
	return nil
}

func (e *Engine) worker(ctx context.Context) {
	firstTurns := 0
	for ctx.Err() == nil {
		j := e.nextJob(ctx, firstTurns)
		if j == nil {
			return
		}
		if j.firstHead {
			firstTurns = min(3, firstTurns+1)
		} else {
			firstTurns = 0
		}
		work, cancel := context.WithTimeout(j.ctx, 90*time.Second)
		res, err := e.turn(work, j)
		cancel()
		e.mu.Lock()
		delete(e.active, j.key.id)
		if errors.Is(err, errMore) && ctx.Err() == nil {
			e.enqueue(j)
			e.mu.Unlock()
			continue
		}
		e.signal()
		j.result, j.err = res, err
		delete(e.jobs, j.key)
		close(j.done)
		e.mu.Unlock()
		j.finish()
	}
}

func (e *Engine) turn(ctx context.Context, j *job) (Result, error) {
	k := j.key
	var delayed, missing bool
	if err := e.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM mobile_retry WHERE show_id=$1 AND page=$2 AND retry_at>now()),
 EXISTS(SELECT FROM mobile_missing_show WHERE show_id=$1 AND retry_at>now())`, k.id, k.page).Scan(&delayed, &missing); err != nil {
		return Result{}, err
	}
	if missing {
		return Result{}, mobileprovider.ErrShowMissing
	}
	if delayed {
		return Result{}, ErrBusy
	}
	r, err := e.build(ctx, j)
	if errors.Is(err, errMore) {
		return r, err
	}
	if errors.Is(err, mobileprovider.ErrShowMissing) {
		// Only an authoritative response for the show itself sets this cache.
		_, dbErr := e.pool.Exec(ctx, `WITH missing AS (INSERT INTO mobile_missing_show VALUES($1,now()+interval '6 hours')
  ON CONFLICT(show_id) DO UPDATE SET retry_at=excluded.retry_at)
  DELETE FROM mobile_retry WHERE show_id=$1`, k.id)
		if dbErr != nil {
			return r, dbErr
		}
		return r, err
	}
	if err != nil {
		e.event(ctx, "refresh_failed", 1)
		slog.WarnContext(ctx, "feed refresh failed", "show", k.id, "page", k.page, "error", err)
		_, dbErr := e.pool.Exec(ctx, `INSERT INTO mobile_retry(show_id,page,retry_at) VALUES($1,$2,now()+interval '1 minute')
   ON CONFLICT(show_id,page) DO UPDATE SET retry_at=excluded.retry_at`, k.id, k.page)
		if dbErr != nil {
			return r, errors.Join(err, dbErr)
		}
	} else {
		e.event(ctx, "refresh_complete", 1)
		var first *time.Time
		err = e.pool.QueryRow(ctx, `DELETE FROM mobile_retry WHERE show_id=$1 AND page=$2 RETURNING first_requested_at`, k.id, k.page).Scan(&first)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
		if err == nil && first != nil && j.firstHead && e.obs != nil {
			e.obs.ObserveFirstFeedReady(ctx, time.Since(*first))
		}
	}
	return r, err
}

func (e *Engine) markPlayable(ctx context.Context, j *job) {
	if !j.firstHead {
		return
	}
	j.readyOnce.Do(func() {
		e.recordFirstPlayable(ctx, j.key.id)
		close(j.playable)
	})
}

func (e *Engine) recordFirstPlayable(ctx context.Context, id string) {
	var age float64
	err := e.pool.QueryRow(ctx, `UPDATE mobile_retry SET first_playable_at=clock_timestamp()
 WHERE show_id=$1 AND page=0 AND first_requested_at IS NOT NULL AND first_playable_at IS NULL
 RETURNING extract(epoch FROM first_playable_at-first_requested_at)::float8`, id).Scan(&age)
	if err == nil && e.obs != nil {
		e.obs.ObserveFirstPlayable(ctx, time.Duration(age*float64(time.Second)))
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
		slog.WarnContext(ctx, "recording first playable episode", "error", err)
	}
}

func (e *Engine) OldestFirstSubscription(ctx context.Context) (time.Duration, error) {
	var seconds float64
	err := e.pool.QueryRow(ctx, `SELECT coalesce(extract(epoch FROM now()-min(first_requested_at)),0)::float8 FROM mobile_retry r
 WHERE page=0 AND first_requested_at IS NOT NULL AND first_playable_at IS NULL
 AND coalesce(last_requested_at,first_requested_at)>now()-interval '24 hours'
 AND NOT EXISTS(SELECT FROM mobile_page p WHERE p.show_id=r.show_id AND p.page=0 AND p.body<>'')`).Scan(&seconds)
	return time.Duration(seconds * float64(time.Second)), err
}

func (e *Engine) resume(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := e.resumeHeads(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "resuming first subscriptions", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e *Engine) resumeHeads(ctx context.Context) error {
	if _, err := e.pool.Exec(ctx, `DELETE FROM mobile_missing_show WHERE retry_at<=now()`); err != nil {
		return err
	}
	rows, err := e.pool.Query(ctx, `SELECT r.show_id FROM mobile_retry r WHERE page=0 AND first_requested_at IS NOT NULL
 AND coalesce(last_requested_at,first_requested_at)>now()-interval '24 hours' AND retry_at<=now()
 AND NOT EXISTS(SELECT FROM mobile_page p WHERE p.show_id=r.show_id AND p.page=0 AND p.body<>'')
 ORDER BY first_requested_at LIMIT 128`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if e.schedule(pageKey{id, 0}, true) == nil {
			break
		}
	}
	return nil
}
