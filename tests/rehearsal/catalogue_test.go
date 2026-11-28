package rehearsal

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/httpapi"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobilefeed"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
)

const serial = "562cc5e5-6b41-4b76-8d36-f71ab5b9a2e6"

var order = []string{"fbd920dc-4246-47ed-a673-048cfdde2c41", "578a79f1-13f5-4dba-b90f-96b6f56f7288", "1678bfb4-8a4c-4934-ab9a-6d4ed12e0950", "05bcd924-5846-4d4f-ac44-c51b3fef5f7c"}

type captured struct {
	Metadata, Layout, AOD json.RawMessage
	Probe                 struct {
		Type, Range, PrefixHex string
		Status                 int
	}
}

func (e captured) url() string {
	var a struct{ Sources []struct{ URL string } }
	if err := json.Unmarshal(e.AOD, &a); err != nil {
		panic(err)
	}
	return a.Sources[0].URL
}

type upstream struct {
	t                    *testing.T
	holdFirstUntilSecond chan struct{}
	holdSecond           chan struct{}
	episodes             map[string]captured
	concept, information []byte
	cards                []json.RawMessage
	visible              int
	split                bool
	slowInformation      bool
	informationDelay     time.Duration
	broken               bool
	mu                   sync.Mutex
	counts               map[string]int
}

func newUpstream(t *testing.T) *upstream {
	read := func(name string) []byte {
		b, err := os.ReadFile("../../internal/mobileprovider/testdata/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	u := &upstream{t: t, visible: 2, concept: read("concept"), information: read("information"), counts: map[string]int{}}
	if err := json.Unmarshal(read("serial-episodes"), &u.episodes); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Highlights []struct{ Items []json.RawMessage }
	}
	if err := json.Unmarshal(read("serial-list"), &list); err != nil {
		t.Fatal(err)
	}
	u.cards = list.Highlights[1].Items
	return u
}
func (u *upstream) RoundTrip(r *http.Request) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	name := mobileprovider.Endpoint(r)
	var data []byte
	header := http.Header{}
	status := 200
	id := filepath.Base(r.URL.Path)
	switch name {
	case "list":
		if u.broken {
			data = []byte("{")
			break
		}
		continuation := id == "highlight"
		cards := u.cards[:u.visible]
		h := map[string]any{"metadata": map[string]any{"playlist": map[string]any{}}}
		if u.split {
			if continuation {
				if r.URL.Query().Get("cursor") != "+ opaque /" {
					return nil, fmt.Errorf("changed append cursor")
				}
				cards = cards[1:] // one deliberately overlapping card
			} else {
				cards = cards[:2]
				h["append"] = map[string]any{"path": "layout/" + serial + "/expressions/highlight", "params": map[string]string{"cursor": "+ opaque /"}}
			}
		}
		h["items"] = cards
		if continuation {
			data, _ = json.Marshal(h)
		} else {
			data, _ = json.Marshal(map[string]any{"id": serial, "highlights": []any{h}})
		}
	case "information":
		if u.informationDelay != 0 {
			delay := u.informationDelay
			u.mu.Unlock()
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
			}
			u.mu.Lock()
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
		}
		if u.slowInformation {
			u.counts[name]++
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		if id == "informations" {
			data = u.information
		} else {
			data = u.concept
		}
	case "editorial":
		data = u.episodes[id].Layout
	case "metadata":
		if gate := u.holdFirstUntilSecond; gate != nil {
			switch id {
			case order[0]:
				u.mu.Unlock()
				select {
				case <-gate:
				case <-time.After(700 * time.Millisecond):
				}
				u.mu.Lock()
				select {
				case <-gate:
				default:
					return nil, fmt.Errorf("slow first episode blocked independent episode")
				}
			case order[1]:
				u.holdFirstUntilSecond = nil
				close(gate)
			}
		}
		if id == order[1] && u.holdSecond != nil {
			gate := u.holdSecond
			u.mu.Unlock()
			select {
			case <-gate:
			case <-r.Context().Done():
			}
			u.mu.Lock()
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
		}
		data = u.episodes[id].Metadata
	case "aod":
		data = u.episodes[id].AOD
	default:
		return nil, fmt.Errorf("unexpected operation %q", name)
	}
	if data == nil && status == 200 {
		return nil, fmt.Errorf("missing sample for %s", r.URL)
	}
	u.counts[name]++
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)), Request: r}, nil
}

func database(t *testing.T) *pgxpool.Pool {
	dsn := os.Getenv("REHEARSAL_DATABASE_URL")
	if dsn == "" {
		t.Skip("set REHEARSAL_DATABASE_URL to run disposable PostgreSQL rehearsal")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "catalogue_test_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		if err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	if err := goose.Up(db, "../../cmd/migrate/migrations"); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestPublicCatalogue(t *testing.T) {
	pool := database(t)
	u := newUpstream(t)
	ctx, cancel := context.WithCancel(t.Context())
	provider := mobileprovider.New(&http.Client{Transport: u})
	engine := mobilefeed.New(ctx, pool, provider, "https://rss.example", time.Hour, nil)
	t.Cleanup(func() { cancel(); engine.Wait() })
	h := (&httpapi.Server{Search: provider, Feeds: engine, PublicBaseURL: "https://rss.example"}).Routes()
	poll := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	guids := func(body string) []string {
		var f struct {
			Items []struct {
				GUID  string `xml:"guid"`
				Audio struct {
					URL    string `xml:"url,attr"`
					Length int64  `xml:"length,attr"`
					Type   string `xml:"type,attr"`
				} `xml:"enclosure"`
			} `xml:"channel>item"`
		}
		if err := xml.Unmarshal([]byte(body), &f); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, i := range f.Items {
			if i.Audio.Length != 0 || i.Audio.Type != "audio/mp4" || i.Audio.URL == "" {
				t.Fatal(i)
			}
			ids = append(ids, i.GUID)
		}
		return ids
	}
	path := "/rss/" + serial
	if w := poll("/audio/old-id"); w.Code != 404 {
		t.Fatal(w.Code)
	}
	first := poll(path)
	if first.Code != 200 || !slices.Equal(guids(first.Body.String()), order[:2]) {
		t.Fatal(first.Body.String())
	}
	if w := poll(path); w.Header().Get("X-Feed-State") != "fresh" || first.Body.String() != w.Body.String() {
		t.Fatal(w.Code)
	}
	u.mu.Lock()
	if u.counts["list"] != 1 || u.counts["metadata"] != 2 {
		t.Fatal(u.counts)
	}
	u.visible = 4
	u.split = true
	u.mu.Unlock()
	if _, err := pool.Exec(ctx, "UPDATE mobile_page SET listed_at=now()-interval '3 hours'"); err != nil {
		t.Fatal(err)
	}
	// A conditional poll must still schedule the stale head refresh.
	stale := httptest.NewRecorder()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("If-None-Match", first.Header().Get("ETag"))
	h.ServeHTTP(stale, req)
	if stale.Code != 304 || stale.Header().Get("X-Feed-State") != "stale" || stale.Body.Len() != 0 {
		t.Fatal(stale.Code)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		var updated bool
		if err := pool.QueryRow(ctx, `SELECT position('page=1' in body)>0 FROM mobile_page WHERE show_id=$1 AND page=0`, serial).Scan(&updated); err != nil {
			t.Fatal(err)
		}
		if updated {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing continuation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	archive := poll(path + "?page=1")
	if !slices.Equal(guids(archive.Body.String()), order[2:]) {
		t.Fatal(archive.Body.String())
	}
	u.mu.Lock()
	if u.counts["metadata"] != 4 || u.counts["list"] != 3 {
		t.Fatal(u.counts)
	}
	u.broken = true
	u.mu.Unlock()
	if _, err := pool.Exec(ctx, "UPDATE mobile_page SET listed_at=now()-interval '3 hours' WHERE page=0"); err != nil {
		t.Fatal(err)
	}
	if w := poll(path); w.Code != 200 || len(guids(w.Body.String())) != 2 {
		t.Fatal(w.Code)
	}
}

func TestBuildingFeedShowsRealProgressAndSharesWork(t *testing.T) {
	pool := database(t)
	u := newUpstream(t)
	u.holdSecond = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	engine := mobilefeed.New(ctx, pool, mobileprovider.New(&http.Client{Transport: u}), "https://rss.example", time.Hour, nil)
	t.Cleanup(func() { cancel(); engine.Wait() })
	h := (&httpapi.Server{Feeds: engine}).Routes()
	poll := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/rss/"+serial, nil))
		return w
	}
	started := time.Now()
	responses := make(chan *httptest.ResponseRecorder, 3)
	for range 3 {
		go func() { responses <- poll() }()
	}
	for range 3 {
		r := <-responses
		if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" || r.Header().Get("X-Feed-State") != "building" || !strings.Contains(r.Body.String(), "en cours de préparation") || strings.Count(r.Body.String(), "<item>") != 1 {
			t.Fatal(r.Code, r.Body.String())
		}
	}
	if elapsed := time.Since(started); elapsed >= 4*time.Second {
		t.Fatalf("listener waited %s for playable preview", elapsed)
	}
	var saved int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM mobile_page WHERE body<>''").Scan(&saved); err != nil || saved != 0 {
		t.Fatal(saved, err)
	}
	close(u.holdSecond)
	r := poll()
	if r.Code != 200 || r.Header().Get("X-Feed-State") != "fresh" || strings.Count(r.Body.String(), "<item>") != 2 {
		t.Fatal(r.Code, r.Body.String())
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.counts["metadata"] != 2 {
		t.Fatal(u.counts)
	}
}

func TestSlowEpisodeDoesNotBlockIndependentEpisodes(t *testing.T) {
	pool := database(t)
	u := newUpstream(t)
	u.holdFirstUntilSecond = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	engine := mobilefeed.New(ctx, pool, mobileprovider.New(&http.Client{Transport: u}), "https://rss.example", time.Hour, nil)
	defer func() { cancel(); engine.Wait() }()
	r, err := engine.Feed(ctx, serial, 0)
	if err != nil || r.State != "fresh" || strings.Count(r.Body, "<item>") != 2 {
		t.Fatalf("state=%s err=%v", r.State, err)
	}
}
