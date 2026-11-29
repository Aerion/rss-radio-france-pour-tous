package mobilefeed

import (
	"encoding/xml"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
)

func TestSharedGUIDUpgradeAndPublication(t *testing.T) {
	pool, migrations := setup(t)
	ctx := t.Context()
	if _, err := migrations.UpTo(ctx, 19); err != nil {
		t.Fatal(err)
	}
	execSQL(t, pool, `INSERT INTO manifestation_cache(manifestation_id,diffusion_id,url)
		VALUES ('recording','original','old.mp3')`)
	execSQL(t, pool, `INSERT INTO mobile_identity VALUES
		('original','recording',true,'old.mp3'), ('airing','recording',true,'new.mp3'),
		('third','recording',true,'third.mp3'), ('outside','third',true,'outside.mp3'),
		('untouched','old-guid',true,'unrelated.mp3')`)
	execSQL(t, pool, `INSERT INTO mobile_page(show_id,page,cursor_in,cursor_next,ids,listed_at,rendered_at,body)
		VALUES ('show',0,'','next','{original,airing}',now(),now(),'kept snapshot'),
		       ('show',1,'next','','{third}',now(),now(),'kept archive'),
		       ('other',0,'','','{untouched}',now(),now(),'unrelated')`)
	if _, err := migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"original": "recording", "airing": "airing", "third": "rf-broadcast:third", "outside": "third", "untouched": "old-guid"} {
		var got string
		if err := pool.QueryRow(ctx, "SELECT guid FROM mobile_identity WHERE episode_id=$1", id).Scan(&got); err != nil || got != want {
			t.Errorf("GUID for %s = %q, want %q (%v)", id, got, want, err)
		}
	}
	var stale, fresh int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE rendered_at<listed_at AND body LIKE 'kept%'),count(*) FILTER (WHERE rendered_at>=listed_at AND body='unrelated') FROM mobile_page`).Scan(&stale, &fresh); err != nil || stale != 2 || fresh != 1 {
		t.Fatalf("saved pages: stale=%d fresh=%d err=%v", stale, fresh, err)
	}

	// Rebuild both page bodies using only locally saved catalogue data.
	execSQL(t, pool, `INSERT INTO mobile_channel(show_id,details,checked_at)
		VALUES ('show','{"Title":"Show"}',now())`)
	execSQL(t, pool, `INSERT INTO mobile_episode(episode_id,details,checked_at)
		SELECT episode_id,jsonb_build_object('ID',episode_id,'Title',episode_id,'URL',enclosure_url),now()
		FROM mobile_identity`)
	cached := &Engine{pool: pool, ttl: time.Hour}
	for page, want := range [][]string{{"recording", "airing"}, {"rf-broadcast:third"}} {
		k := pageKey{"show", page}
		if _, err := cached.build(ctx, &job{key: k}); err != nil {
			t.Fatal(err)
		}
		got, err := cached.Feed(ctx, k.id, k.page)
		if err != nil || got.State != "fresh" {
			t.Fatalf("rebuilt page %d: state=%s err=%v", page, got.State, err)
		}
		var doc struct {
			GUIDs []string `xml:"channel>item>guid"`
		}
		if err := xml.Unmarshal([]byte(got.Body), &doc); err != nil || !slices.Equal(doc.GUIDs, want) {
			t.Fatalf("RSS page %d: GUIDs %v, want %v (%v)", page, doc.GUIDs, want, err)
		}
	}

	execSQL(t, pool, `INSERT INTO mobile_alias VALUES ('recording','new-airing',true)`)
	ep := mobileprovider.Episode{ID: "new-airing", URL: "https://example.test/new.mp3", Published: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	engine := &Engine{pool: pool, api: &episodeFixture{episode: ep}}
	got, err := engine.fill(ctx, episodeRow{id: ep.ID, guid: ep.ID}, false)
	if err != nil || got.guid != ep.ID {
		t.Fatalf("new airing reused recording identity: %q %v", got.guid, err)
	}

	// A cached episode with no sealed identity can be served by the preview path.
	rows := []episodeRow{{id: "outside-preview", guid: "recording", details: ep, checked: &ep.Published}}
	if err := engine.sealCached(ctx, rows); err != nil {
		t.Fatal(err)
	}
	items, _ := itemsFrom("show", rows)
	if len(items) != 1 || items[0].GUID.Value != "outside-preview" {
		t.Fatalf("preview GUID: %+v", items)
	}
}

func TestConcurrentBroadcastsClaimSharedGUID(t *testing.T) {
	pool, migrations := setup(t)
	ctx := t.Context()
	if _, err := migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type claim struct {
		id, guid string
		err      error
	}
	results := make(chan claim, 8)
	for n := range cap(results) {
		go func() {
			id := fmt.Sprintf("airing-%d", n)
			<-start
			var guid string
			err := pool.QueryRow(ctx, `INSERT INTO mobile_identity VALUES ($1,'shared',true,'audio') ON CONFLICT(episode_id) DO UPDATE SET enclosure_url=excluded.enclosure_url RETURNING guid`, id).Scan(&guid)
			results <- claim{id, guid, err}
		}()
	}
	close(start)
	seen := map[string]bool{}
	for range cap(results) {
		r := <-results
		if r.err != nil || seen[r.guid] || (r.guid != "shared" && r.guid != r.id) {
			t.Errorf("claim: %+v", r)
		}
		seen[r.guid] = true
		var again string
		if err := pool.QueryRow(ctx, `INSERT INTO mobile_identity VALUES ($1,'changed',true,'new audio') ON CONFLICT(episode_id) DO UPDATE SET enclosure_url=excluded.enclosure_url RETURNING guid`, r.id).Scan(&again); err != nil || again != r.guid {
			t.Errorf("repeat publication: guid=%q, want %q (%v)", again, r.guid, err)
		}
	}
	if !seen["shared"] {
		t.Error("original shared GUID lost")
	}
}
