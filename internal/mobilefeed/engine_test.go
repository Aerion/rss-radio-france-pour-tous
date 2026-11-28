package mobilefeed

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"os"
	"testing"
	"time"
)

const archivedID = "02b8442a-a846-102e-863a-fcfcfc001444"
const archiveGUID = "0d1fe112-1e43-43ff-8227-7af9a63f69db"

func setup(t *testing.T) (*pgxpool.Pool, *goose.Provider) {
	t.Helper()
	ctx := t.Context()
	dsn := os.Getenv("RF_MIGRATION_TEST_DATABASE")
	if dsn == "" {
		t.Skip("set RF_MIGRATION_TEST_DATABASE to a disposable PostgreSQL database")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("mobile_feed_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		_, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Error(err)
		}
	})
	cfg = cfg.Copy()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDB(*cfg.ConnConfig)
	t.Cleanup(func() { db.Close() })
	migrations, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("../../cmd/migrate/migrations"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 9); err != nil {
		t.Fatal(err)
	}
	return pool, migrations
}

func execSQL(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestPopulatedMigrationAndMobileArchive(t *testing.T) {
	pool, migrations := setup(t)
	ctx := t.Context()
	var capture struct {
		Body       string
		Diffusions json.RawMessage
	}
	data, err := os.ReadFile("testdata/legacy-page-258.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &capture); err != nil {
		t.Fatal(err)
	}
	const legacyWrite = `INSERT INTO feed_cache(show_id,page,body,show_title,diffusions,had_degraded,first_diffusion_id)
        VALUES ('nuits',258,$1,'Les Nuits',$2,false,$3)`
	execSQL(t, pool, legacyWrite, capture.Body, capture.Diffusions, archivedID)
	execSQL(t, pool, `INSERT INTO manifestation_cache(manifestation_id,diffusion_id,url,principal)
        VALUES ('cutoff-recording','cutoff','https://example.test/cutoff.mp3',true)`)
	execSQL(t, pool, `INSERT INTO feed_cache(show_id,page,body,show_title,diffusions,had_degraded,first_diffusion_id)
 VALUES('saved',0,'<rss><channel><item><enclosure url="https://media.radiofrance-podcast.net/example.mp3"/></item></channel></rss>','saved','[]',false,'episode')`)
	start := time.Now()
	if _, err = migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("v9 populated fixture to current in %s", time.Since(start))
	if applied, err := migrations.Up(ctx); err != nil || len(applied) != 0 {
		t.Fatalf("second migration %v %v", applied, err)
	}

	var seed bool
	if err := pool.QueryRow(ctx, "SELECT body<>'' AND NOT list_valid FROM mobile_page WHERE show_id='saved' AND page=0").Scan(&seed); err != nil || !seed {
		t.Fatal(seed, err)
	}
	var guid string
	if err := pool.QueryRow(ctx, "SELECT guid FROM mobile_identity WHERE episode_id=$1", archivedID).Scan(&guid); err != nil || guid != archiveGUID {
		t.Fatal(guid, err)
	}
}
func TestJitter(t *testing.T) {
	var early, late bool
	for n := range 100 {
		k := fmt.Sprint(n)
		ttl := jitter(k, time.Hour, 6*time.Minute)
		if ttl < 54*time.Minute || ttl > 66*time.Minute || ttl != jitter(k, time.Hour, 6*time.Minute) {
			t.Fatal(k, ttl)
		}
		early = early || ttl < time.Hour
		late = late || ttl > time.Hour
	}
	if !early || !late {
		t.Fatal("deadlines failed to spread")
	}
}
