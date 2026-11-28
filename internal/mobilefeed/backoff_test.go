package mobilefeed

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
)

type episodeFixture struct {
	Provider
	episode mobileprovider.Episode
}

func (f *episodeFixture) LookupEpisode(context.Context, string, mobileprovider.Episode, bool) (mobileprovider.Episode, error) {
	return f.episode, nil
}

func TestOldMissingAudioEscalatesAcrossReloads(t *testing.T) {
	pool, migrations := setup(t)
	ctx := t.Context()
	if _, err := migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	f := &episodeFixture{episode: mobileprovider.Episode{ID: "missing", Published: time.Now().Add(-60 * 24 * time.Hour)}}
	e := &Engine{pool: pool, api: f}
	for i, delay := range []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour, 0} {
		rows, err := e.episodeRows(ctx, pageKey{"show", 0}, []string{"missing"})
		if err != nil {
			t.Fatal(err)
		}
		if delay == 0 {
			f.episode.URL = "https://example.test/podcast.mp3"
		}
		got, err := e.fill(ctx, rows[0], false)
		if err != nil {
			t.Fatal(err)
		}
		if delay == 0 {
			if got.missingChecks != 0 || !got.recheck().IsZero() {
				t.Fatal("playable episode still scheduled", got)
			}
		} else if want := jitter("missing/missing", delay, delay/10); got.recheck().Sub(*got.checked) != want {
			t.Fatalf("miss %d recheck=%s want %s", i+1, got.recheck().Sub(*got.checked), want)
		}
	}
}

func TestFreshAndUpcomingEpisodeRemainTimely(t *testing.T) {
	now := time.Now()
	r := episodeRow{id: "ep", checked: &now, missingChecks: 3}
	r.details.Published = now.Add(-24 * time.Hour)
	if r.recheck().Sub(now) > 66*time.Minute {
		t.Fatal("recent release delayed")
	}
	r.details.Published = now.Add(3 * time.Hour)
	if !r.recheck().Equal(r.details.Published) {
		t.Fatal("missed release")
	}
}

func TestFirstHeadAdmissionAndFairness(t *testing.T) {
	e := &Engine{lifecycle: t.Context(), active: map[string]bool{}, wake: make(chan struct{}), jobs: make(map[pageKey]*job)}
	for i := range 120 {
		if e.schedule(pageKey{fmt.Sprint(i), 1}, true) == nil {
			t.Fatal(i)
		}
	}
	if e.schedule(pageKey{"stale", 0}, false) != nil {
		t.Fatal("used reserved capacity")
	}
	j := e.schedule(pageKey{"new", 0}, true)
	if j == nil || e.schedule(j.key, true) != j || e.nextJob(t.Context(), 0) != j {
		t.Fatal("first head not prioritized or coalesced")
	}
	delete(e.active, j.key.id)
	e.enqueue(j)
	if e.nextJob(t.Context(), 3) == j {
		t.Fatal("ordinary refresh starved")
	}
}

type firstFeedObserver struct{ elapsed chan time.Duration }

func (o firstFeedObserver) ObserveAudioRecoveryInterval(context.Context, time.Duration) {}
func (o firstFeedObserver) ObserveFirstPlayable(context.Context, time.Duration)         {}
func (o firstFeedObserver) ObserveFeedAge(context.Context, time.Duration)               {}
func (o firstFeedObserver) ObserveCatalogueEvent(context.Context, string, int)          {}
func (o firstFeedObserver) ObserveRefresh(context.Context, string, int, time.Duration)  {}
func (o firstFeedObserver) ObserveFirstFeedReady(_ context.Context, d time.Duration)    { o.elapsed <- d }

func TestFirstHeadTimingSurvivesRetry(t *testing.T) {
	pool, migrations := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	if _, err := migrations.Up(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	obs := firstFeedObserver{make(chan time.Duration, 2)}
	e := New(ctx, pool, nil, "https://rss.example", time.Hour, obs)
	defer func() { cancel(); e.Wait() }()
	execSQL(t, pool, `INSERT INTO mobile_channel VALUES ('show','{"Title":"Known"}',now());
INSERT INTO mobile_page(show_id,page,cursor_in,cursor_next,ids,listed_at) VALUES ('show',0,'','','{}',now());
INSERT INTO mobile_retry(show_id,page,retry_at) VALUES ('show',0,now()+interval '1 minute')`)
	r, err := e.Feed(ctx, "show", 0)
	if err != nil || r.State != "building" {
		t.Fatal(r.State, err)
	}
	var recorded bool
	if err = pool.QueryRow(ctx, "select first_requested_at is not null from mobile_retry where show_id='show'").Scan(&recorded); err != nil || !recorded {
		t.Fatal(recorded, err)
	}
	execSQL(t, pool, "UPDATE mobile_retry SET first_requested_at=now()-interval '2 minutes',retry_at=now()-interval '1 second' WHERE show_id='show'")
	r, err = e.Feed(ctx, "show", 0)
	if err != nil || r.State != "fresh" {
		t.Fatal(r.State, err)
	}
	select {
	case d := <-obs.elapsed:
		if d < 2*time.Minute || d > 3*time.Minute {
			t.Fatal(d)
		}
	default:
		t.Fatal("missing time to first complete feed")
	}
}

type catalogueFixture struct {
	showErr error
	calls   atomic.Int64
}

func (f *catalogueFixture) Show(context.Context, string) (mobileprovider.Show, error) {
	f.calls.Add(1)
	return mobileprovider.Show{Title: "Show"}, f.showErr
}
func (f *catalogueFixture) Page(context.Context, string, string) (mobileprovider.Page, error) {
	return mobileprovider.Page{IDs: []string{"poison", "two", "three", "four", "five", "six"}, Next: "continued"}, nil
}
func (f *catalogueFixture) LookupEpisode(_ context.Context, id string, _ mobileprovider.Episode, _ bool) (mobileprovider.Episode, error) {
	if id == "poison" {
		return mobileprovider.Episode{}, errors.New("invalid episode metadata")
	}
	return mobileprovider.Episode{ID: id, Title: id, URL: "https://media.example/" + id + ".mp3", MIME: "audio/mpeg", Published: time.Now()}, nil
}
func TestColdSubscriptionResumesWithoutPollAndSkipsFailedEpisode(t *testing.T) {
	pool, migrations := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := migrations.UpTo(ctx, 16); err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `INSERT INTO mobile_retry(show_id,page,retry_at,first_requested_at) VALUES('waiting',0,now(),now()-interval '2 minutes')`)
	if _, err := migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	f := &catalogueFixture{}
	e := New(ctx, pool, f, "https://rss.example", time.Hour, nil)
	defer func() { cancel(); e.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var ready bool
		if err := pool.QueryRow(ctx, `SELECT first_playable_at IS NOT NULL AND retry_at>now() FROM mobile_retry WHERE show_id='waiting'`).Scan(&ready); err != nil {
			t.Fatal(err)
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("unfinished subscription did not resume")
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, err := e.Feed(ctx, "waiting", 0)
	if err != nil || r.State != "building" || !strings.Contains(r.Body, `<guid isPermaLink="false">six</guid>`) || !strings.Contains(r.Body, "?page=1") || strings.Count(r.Body, "<item>") != 5 {
		t.Fatal(r, err)
	}
	if age, err := e.OldestFirstSubscription(ctx); err != nil || age != 0 {
		t.Fatal(age, err)
	}
}
func TestShowNegativeCacheAndStaleChannelRecovery(t *testing.T) {
	pool, migrations := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	f := &catalogueFixture{showErr: mobileprovider.ErrShowMissing}
	e := New(ctx, pool, f, "https://rss.example", time.Hour, nil)
	defer func() { cancel(); e.Wait() }()
	for _, page := range []int{0, 0, 7} {
		if _, err := e.Feed(ctx, "gone", page); !errors.Is(err, mobileprovider.ErrShowMissing) {
			t.Fatal(page, err)
		}
	}
	if f.calls.Load() != 1 {
		t.Fatal(f.calls.Load())
	}
	execSQL(t, pool, `UPDATE mobile_missing_show SET retry_at=now()-interval '1 second'`)
	f.showErr = errors.New("upstream temporarily unavailable")
	if _, err := e.Feed(ctx, "gone", 0); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if f.calls.Load() != 2 {
		t.Fatal("expired negative was not revalidated", f.calls.Load())
	}
	execSQL(t, pool, `INSERT INTO mobile_channel(show_id,details,checked_at) VALUES('cached','{"Title":"Cached"}',now()-interval '10 days')`)
	for range 2 {
		show, err := e.channel(ctx, "cached")
		if err != nil || show.Title != "Cached" {
			t.Fatal(show, err)
		}
	}
	if f.calls.Load() != 3 {
		t.Fatal("repeated channel metadata lookup", f.calls.Load())
	}
	f.showErr = nil
	execSQL(t, pool, `UPDATE mobile_retry SET retry_at=now() WHERE show_id='gone'`)
	recovered, err := e.Feed(ctx, "gone", 0)
	if err != nil || !strings.Contains(recovered.Body, "<item>") {
		t.Fatal("returned show did not recover", recovered.State, err)
	}
}
func TestSchedulerSkipsBlockedShowsAndKeepsOriginalAge(t *testing.T) {
	e := &Engine{lifecycle: t.Context(), jobs: map[pageKey]*job{}, active: map[string]bool{}, wake: make(chan struct{})}
	a := e.schedule(pageKey{"large", 1}, true)
	b := e.schedule(pageKey{"large", 2}, true)
	if e.nextJob(t.Context(), 3) != a {
		t.Fatal("expected first archive job")
	}
	independent := e.schedule(pageKey{"new", 0}, true)
	if e.nextJob(t.Context(), 3) != independent {
		t.Fatal("blocked archive took second worker")
	}
	a.queued = time.Now().Add(-time.Minute)
	delete(e.active, "large")
	e.enqueue(a)
	if n, age := e.Queue(); n != 2 || age < time.Minute {
		t.Fatal(n, age)
	}
	if e.nextJob(t.Context(), 3) != b {
		t.Fatal("archive continuation jumped ahead of existing work")
	}
}
