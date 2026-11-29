package mobileprovider

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const showID = "562cc5e5-6b41-4b76-8d36-f71ab5b9a2e6"
const archiveID = "02b8442a-a846-102e-863a-fcfcfc001444"

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func client(f transport) *Client                                      { return New(&http.Client{Transport: f}) }
func response(code int, body []byte) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Header: http.Header{}}
}
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, e := os.ReadFile("testdata/" + name + ".json")
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func TestSerialAndPagination(t *testing.T) {
	var l map[string]any
	if err := json.Unmarshal(fixture(t, "serial-list"), &l); err != nil {
		t.Fatal(err)
	}
	h := l["highlights"].([]any)[1].(map[string]any)
	items := h["items"].([]any)
	h["items"] = items[:2]
	path := "layout/" + showID + "/expressions/highlight"
	h["append"] = map[string]any{"path": path, "params": map[string]string{"sort": "atlas", "pageCursor": "x/?a+3=="}}
	first, _ := json.Marshal(l)
	next, _ := json.Marshal(map[string]any{"items": items[2:]})
	visits := 0
	c := client(func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch r.URL.Path {
		case "/sapik/app/layout/" + showID:
			body = fixture(t, "concept")
		case "/sapik/app/layout/" + showID + "/informations":
			body = fixture(t, "information")
		case "/sapik/app/layout/" + showID + "/expressions":
			body = first
		case "/sapik/app/" + path:
			if r.URL.Query().Get("pageCursor") != "x/?a+3==" || r.URL.Query().Get("sort") != "atlas" {
				t.Fatal(r.URL)
			}
			body = next
		default:
			t.Fatal(r.URL)
		}
		visits++
		return response(200, body), nil
	})
	ctx := context.Background()
	s, err := c.Show(ctx, showID)
	if err != nil || !strings.Contains(s.Title, "Chômage") || !strings.Contains(s.Description, "Audrey") || s.Link == "" || s.ImageURL == "" {
		t.Fatalf("show %+v, %v", s, err)
	}
	p, err := c.Page(ctx, showID, "")
	if err != nil || len(p.IDs) != 2 || p.Next == "" {
		t.Fatalf("%+v %v", p, err)
	}
	p2, err := c.Page(ctx, showID, p.Next)
	if err != nil || p2.Next != "" {
		t.Fatalf("%+v %v", p2, err)
	}
	want := []string{"fbd920dc-4246-47ed-a673-048cfdde2c41", "578a79f1-13f5-4dba-b90f-96b6f56f7288", "1678bfb4-8a4c-4934-ab9a-6d4ed12e0950", "05bcd924-5846-4d4f-ac44-c51b3fef5f7c"}
	if !slices.Equal(append(p.IDs, p2.IDs...), want) || visits != 4 {
		t.Fatal(p, p2, visits)
	}
}
func TestArchive(t *testing.T) {
	var outcomes []string
	var attempts []string
	c := client(func(r *http.Request) (*http.Response, error) {
		op := Endpoint(r)
		attempts = append(attempts, op)
		switch op {
		case "metadata":
			return response(200, fixture(t, "archive-metadata")), nil
		case "editorial":
			return response(200, fixture(t, "archive-editorial")), nil
		case "aod":
			return response(200, fixture(t, "aod")), nil
		case "probe":
			return response(200, []byte("ID3\x04\x00\x00example")), nil
		default:
			t.Fatalf("unexpected %v", op)
			return nil, nil
		}
	})
	c.Observe = func(_ context.Context, o string, n int) { outcomes = append(outcomes, o) }
	e, err := c.Episode(context.Background(), archiveID)
	if err != nil || e.ID != archiveID || e.Published.Year() != 2011 || e.MIME != "audio/mpeg" || e.Duration != 75 || e.ImageURL == "" || e.Link == "" {
		t.Fatal(e, err)
	}
	var l layout
	_ = json.Unmarshal(fixture(t, "archive-editorial"), &l)
	pos := 0
	for _, item := range l.Highlights[0].Items {
		p := strings.Index(e.Description[pos:], strings.TrimSpace(item.Widget.Content))
		if p < 0 {
			t.Fatalf("missing block %q", item.Widget.Content)
		}
		pos += p + len(strings.TrimSpace(item.Widget.Content))
	}
	if len(l.Highlights[0].Items) != 15 || !slices.Equal(attempts, []string{"metadata", "aod", "editorial"}) || len(outcomes) != 0 {
		t.Fatal(attempts, outcomes)
	}
}
func TestRetryClassAndParserFailure(t *testing.T) {
	var attempts []bool
	c := client(func(r *http.Request) (*http.Response, error) {
		attempts = append(attempts, IsRetry(r))
		if len(attempts) == 1 {
			res := response(429, nil)
			res.Header.Set("Retry-After", "0")
			return res, nil
		}
		return response(200, []byte(`{"id":"`+showID+`","highlights":[]}`)), nil
	})
	var outcome string
	c.Observe = func(_ context.Context, s string, _ int) { outcome = s }
	if _, err := c.Page(context.Background(), showID, ""); err == nil || outcome != "empty_page" || !slices.Equal(attempts, []bool{false, true}) {
		t.Fatal(err, outcome, attempts)
	}
}
func TestDownloadFallback(t *testing.T) {
	for _, status := range []int{200, 404, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			c := client(func(r *http.Request) (*http.Response, error) {
				switch Endpoint(r) {
				case "metadata":
					return response(200, fixture(t, "archive-metadata")), nil
				case "editorial":
					return response(200, fixture(t, "archive-editorial")), nil
				case "aod":
					return response(200, []byte(`{"sources":[]}`)), nil
				case "download":
					return response(status, fixture(t, "aod")), nil
				case "probe":
					r := response(status, []byte{0xff, 0xfb, 0x90, 0x00})
					r.Header.Set("Retry-After", "0")
					return r, nil
				default:
					return nil, errors.New("unexpected endpoint")
				}
			})
			e, err := c.Episode(context.Background(), archiveID)
			if (err != nil) != (status == 503) || (e.URL != "") != (status == 200) {
				t.Fatal(e, err)
			}
		})
	}
}

func TestPreferredPublicURL(t *testing.T) {
	var variants sources
	_ = json.Unmarshal(fixture(t, "serialaod"), &variants)
	mp3 := variants.Sources[1].URL
	c := client(func(r *http.Request) (*http.Response, error) {
		switch Endpoint(r) {
		case "metadata":
			return response(200, fixture(t, "archive-metadata")), nil
		case "editorial":
			return response(200, fixture(t, "archive-editorial")), nil
		case "aod":
			return response(200, fixture(t, "serialaod")), nil
		case "probe":
			if r.URL.String() != mp3 {
				t.Fatal("expected existing public URL", r.URL)
			}
			return response(200, []byte("ID3\x04\x00\x00public")), nil
		default:
			return nil, errors.New("unexpected call")
		}
	})
	e, err := c.Episode(WithPreferredURL(context.Background(), mp3), archiveID)
	if err != nil || e.URL != mp3 || e.MIME != "audio/mpeg" {
		t.Fatal(e, err)
	}
}

func TestFourPartSerialSources(t *testing.T) {
	var episodes map[string]struct {
		Metadata, Layout, AOD json.RawMessage
		Probe                 struct {
			Type, Range, PrefixHex string
			Status                 int
		}
	}
	if err := json.Unmarshal(fixture(t, "serial-episodes"), &episodes); err != nil {
		t.Fatal(err)
	}
	for id, sample := range episodes {
		t.Run(id, func(t *testing.T) {
			var calls []string
			c := client(func(r *http.Request) (*http.Response, error) {
				op := Endpoint(r)
				calls = append(calls, op)
				switch op {
				case "metadata":
					return response(200, sample.Metadata), nil
				case "editorial":
					return response(200, sample.Layout), nil
				case "aod":
					return response(200, sample.AOD), nil
				case "probe":
					pre, err := hex.DecodeString(sample.Probe.PrefixHex)
					if err != nil {
						t.Fatal(err)
					}
					b := make([]byte, 512)
					copy(b, pre)
					res := response(sample.Probe.Status, b)
					res.Header.Set("Content-Range", sample.Probe.Range)
					res.Header.Set("Content-Type", sample.Probe.Type)
					return res, nil
				default:
					t.Fatalf("unexpected %v", op)
					return nil, nil
				}
			})
			ep, err := c.Episode(context.Background(), id)
			if err != nil || ep.ID != id || ep.Published.Year() != 2026 || ep.Title == "" || ep.Description == "" || ep.MIME != "audio/mp4" || ep.Length != 0 || ep.ImageURL == "" || ep.Duration <= 0 || !slices.Equal(calls, []string{"metadata", "aod", "editorial"}) {
				t.Fatal(ep, err, calls)
			}
		})
	}
}

// Run explicitly to check the actual mobile page envelopes without crawling
// a catalogue. Keep CI deterministic and offline by default.
func TestSamplePublicPagination(t *testing.T) {
	if os.Getenv("RF_MOBILE_LIVE_TEST") != "1" {
		t.Skip("public sample requires RF_MOBILE_LIVE_TEST=1")
	}
	c := New(nil)
	for _, id := range []string{"0b91efaf-26e6-11e4-907f-782bcb6744eb", "0a41bdd2-4a6d-4fb2-b2d1-ca42d2dc5381"} {
		first, err := c.Page(t.Context(), id, "")
		if err != nil || first.Next == "" {
			t.Fatal(id, err)
		}
		after, err := c.Page(t.Context(), id, first.Next)
		if err != nil {
			t.Fatal(id, err)
		}
		overlap := 0
		for _, item := range after.IDs {
			if slices.Contains(first.IDs, item) {
				overlap++
			}
		}
		t.Logf("%s first=%d next=%d overlap=%d last=%s", id, len(first.IDs), len(after.IDs), overlap, after.IDs[len(after.IDs)-1])
	}
}

func TestPreservePublishedDownloadRedirect(t *testing.T) {
	var variants sources
	_ = json.Unmarshal(fixture(t, "aod"), &variants)
	mp3 := variants.Sources[0].URL
	filename := mp3[strings.LastIndex(mp3, "/")+1:]
	proxy := "https://proxycast.radiofrance.fr/6aa0120f-5820-4ad1-a5b8-15c394a1a7c3/" + filename
	preferred := preferPublicURL(variants.Sources, proxy)
	if len(preferred) != 2 || preferred[0].URL != proxy || preferred[1].URL != mp3 {
		t.Fatal(preferred)
	}
	if got := preferPublicURL(variants.Sources, proxy+"-replaced"); len(got) != 1 {
		t.Fatal(got)
	}
	partner := "https://audio.partner.example/" + filename
	if got := preferPublicURL([]source{{URL: partner}}, proxy); len(got) != 1 || got[0].URL != partner {
		t.Fatal(got)
	}
}

func TestPartnerRecording(t *testing.T) {
	const partner = "https://audio.partner.example/episode.mp3?edition=1"
	for _, endpoint := range []string{"aod", "download"} {
		t.Run(endpoint, func(t *testing.T) {
			c := client(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "api.radiofrance.fr" {
					t.Fatalf("unexpected media fetch %v", r.URL)
				}
				if Endpoint(r) == endpoint {
					return response(200, []byte(`{"sources":[
						{"url":"http://audio.partner.example/file.mp3"},
						{"url":"https:///file.mp3"},
						{"url":"https://user@audio.partner.example/file.mp3"},
						{"url":"https://audio.partner.example:8080/file.mp3"},
						{"url":"https://audio.partner.example/file.txt"},
						{"url":"`+partner+`"}]}`)), nil
				}
				return response(200, []byte(`{"sources":[]}`)), nil
			})
			ep, err := c.recording(t.Context(), archiveID)
			if err != nil || ep.URL != partner || ep.MIME != "audio/mpeg" {
				t.Fatal(ep, err)
			}
		})
	}
}

func TestExplicitEmptyPlaylist(t *testing.T) {
	c := client(func(*http.Request) (*http.Response, error) {
		return response(200, []byte(`{"id":"show","highlights":[{"format":"list","metadata":{"playlist":{"title":"Archive"}},"items":[]}]}`)), nil
	})
	p, err := c.Page(t.Context(), "show", "")
	if err != nil || p.IDs == nil || len(p.IDs) != 0 || p.Next != "" {
		t.Fatalf("explicit empty playlist %+v: %v", p, err)
	}
}
func TestPlayableArchiveWithoutEditorialLayout(t *testing.T) {
	c := client(func(r *http.Request) (*http.Response, error) {
		switch Endpoint(r) {
		case "metadata":
			return response(200, fixture(t, "archive-metadata")), nil
		case "editorial":
			return response(404, nil), nil
		case "aod":
			return response(200, fixture(t, "aod")), nil
		}
		return nil, errors.New("unexpected endpoint")
	})
	ep, err := c.Episode(t.Context(), archiveID)
	if err != nil || ep.Title == "" || ep.URL == "" || ep.MIME != "audio/mpeg" {
		t.Fatal(ep, err)
	}
}

func TestMissingAudioRecoveryOnlyPaysForMetadataWhenPlayable(t *testing.T) {
	var calls []string
	playable := false
	editorialStatus := 500
	c := client(func(r *http.Request) (*http.Response, error) {
		op := Endpoint(r)
		calls = append(calls, op)
		switch op {
		case "metadata":
			return response(200, fixture(t, "archive-metadata")), nil
		case "aod":
			if playable {
				return response(200, fixture(t, "aod")), nil
			}
			fallthrough
		case "download":
			return response(200, []byte(`{"sources":[]}`)), nil
		case "editorial":
			return response(editorialStatus, fixture(t, "archive-editorial")), nil
		}
		return nil, errors.New("unexpected operation")
	})
	previous := Episode{}
	for _, want := range [][]string{{"metadata", "aod", "download"}, {"aod", "download"}, {"aod", "metadata"}, {"editorial"}, {"editorial"}} {
		calls = nil
		next, err := c.LookupEpisode(t.Context(), archiveID, previous, true)
		if err != nil || !slices.Equal(calls, want) {
			t.Fatal(err, calls, want)
		}
		switch {
		case len(want) == 2 && want[1] == "download":
			playable = true
		case want[0] == "editorial" && editorialStatus == 500:
			if next.URL == "" || next.DescriptionRetryAt.IsZero() {
				t.Fatal("lost audio during editorial outage", next)
			}
			editorialStatus = 200
		}
		previous = next
	}
	if previous.Description == "" || previous.URL == "" || !previous.DescriptionRetryAt.IsZero() {
		t.Fatal(previous)
	}
}

func TestFirstBroadcastDateFromEpisodeHeader(t *testing.T) {
	for _, tc := range []struct{ subtitle, want string }{
		{"Vendredi 27 novembre 2026 • première diffusion le Jeudi 5 mars 2026", "5 mars 2026"},
		{"première diffusion le 1er août 2022", "1er août 2022"},
		{"Mercredi 25 novembre 2026", ""},
		{"", ""},
	} {
		c := client(func(r *http.Request) (*http.Response, error) {
			if Endpoint(r) != "editorial" {
				t.Fatalf("unexpected lookup %s", Endpoint(r))
			}
			body, err := json.Marshal(map[string]any{"id": archiveID, "header": map[string]any{"bottom": map[string]any{"titles": map[string]string{"subtitle": tc.subtitle}}}, "highlights": []any{}})
			if err != nil {
				t.Fatal(err)
			}
			return response(200, body), nil
		})
		ep := c.describe(t.Context(), Episode{ID: archiveID})
		if ep.FirstBroadcastDate != tc.want {
			t.Errorf("%q: got %q, want %q", tc.subtitle, ep.FirstBroadcastDate, tc.want)
		}
	}
}
