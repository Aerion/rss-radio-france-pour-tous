package httpapi

import (
	"context"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobilefeed"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleRequest_UnknownRoute404(t *testing.T) {
	h := (&Server{}).Routes()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/unknown", nil))

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestHandleRequest_Robots(t *testing.T) {
	h := (&Server{}).Routes()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Errorf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Disallow: /rss/") {
		t.Errorf("body = %q", body)
	}
}

func TestHandleRequest_Homepage(t *testing.T) {
	h := (&Server{}).Routes()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "RSS Radio France pour tous") {
		t.Error("homepage body missing expected title")
	}
}

type responseFeed struct {
	result mobilefeed.Result
	ids    []string
	pages  []int
}

func (f *responseFeed) Feed(_ context.Context, id string, page int) (mobilefeed.Result, error) {
	f.ids = append(f.ids, id)
	f.pages = append(f.pages, page)
	return f.result, nil
}
func TestValidatorsAndCanonicalShowIdentity(t *testing.T) {
	const id = "562cc5e5-6b41-4b76-8d36-f71ab5b9a2e6"
	f := &responseFeed{result: mobilefeed.Result{Body: "one", State: "fresh"}}
	var written int
	h := (&Server{Feeds: f, OnRSSBytes: func(_ context.Context, n int) { written += n }}).Routes()
	poll := func(path, tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/rss/"+path, nil)
		req.Header.Set("If-None-Match", tag)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	initial := poll(strings.ToUpper(id), "")
	tag := initial.Header().Get("ETag")
	if len(tag) < 2 || initial.Body.String() != "one" {
		t.Fatal(initial)
	}
	f.result.State = "stale"
	for _, v := range []string{tag, "W/" + tag, `"a,b", W/` + tag, "*"} {
		r := poll(id, v)
		if r.Code != 304 || r.Body.Len() != 0 || r.Header().Get("ETag") != tag || r.Header().Get("X-Feed-State") != "stale" {
			t.Fatal(r)
		}
	}
	f.result.Body = "two"
	if r := poll(id, tag); r.Code != 200 || r.Body.String() != "two" || r.Header().Get("ETag") == tag {
		t.Fatal(r)
	}
	f.result.State = "building"
	if r := poll(id, "*"); r.Code != 200 || r.Header().Get("ETag") != "" || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(r)
	}
	if len(f.ids) != 7 || written != 9 {
		t.Fatal(f.ids, written)
	}
	for _, got := range f.ids {
		if got != id {
			t.Fatal(got)
		}
	}
}

func TestFormerCharlineSubscriptionsResolveCurrentShow(t *testing.T) {
	const former = "4c3dc888-0b2a-11e3-9f7b-782bcb6744eb"
	const current = "2fbe0b06-c904-4865-97e9-362d2e12ee3a"
	for _, tc := range []struct {
		path string
		page int
	}{
		{former, 0},
		{strings.ToUpper(former) + "?page=7", 7},
		{current + "?page=7", 7},
	} {
		t.Run(tc.path, func(t *testing.T) {
			f := &responseFeed{result: mobilefeed.Result{Body: "episode feed", State: "fresh"}}
			h := (&Server{Feeds: f}).Routes()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/rss/"+tc.path, nil))
			if rec.Code != http.StatusOK || rec.Body.String() != "episode feed" {
				t.Fatalf("HTTP %d, body %q", rec.Code, rec.Body.String())
			}
			if len(f.ids) != 1 || f.ids[0] != current || f.pages[0] != tc.page {
				t.Fatalf("feed calls for IDs %v, pages %v", f.ids, f.pages)
			}
		})
	}
}
