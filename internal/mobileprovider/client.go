// Package mobileprovider reads the public catalogue used by the Radio France mobile app.
package mobileprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const apiBase = "https://api.radiofrance.fr"
const sapik = apiBase + "/sapik/app/"
const transistor = apiBase + "/apprftransistor/"
const maxJSON = 12 << 20

type Show struct{ Title, Description, ImageURL, Link string }
type Page struct {
	IDs  []string
	Next string
}
type Episode struct {
	ID, Title, Description, ImageURL, Link string
	URL, MIME, RecordingID                 string
	Length, Duration                       int64
	Published                              time.Time
	FirstBroadcastDate                     string    `json:",omitempty"`
	DescriptionRetryAt                     time.Time `json:",omitzero"`
}

type Client struct {
	http    *http.Client
	Observe func(context.Context, string, int)
}

func New(client *http.Client) *Client {
	if client == nil {
		client = http.DefaultClient
	}
	hc := *client
	if hc.Timeout == 0 {
		hc.Timeout = 15 * time.Second
	}
	prior := hc.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many upstream redirects")
		}
		if req.URL.Scheme != "https" || req.URL.Host != "api.radiofrance.fr" || req.URL.User != nil {
			return errors.New("unexpected catalogue redirect destination")
		}
		if prior != nil {
			return prior(req, via)
		}
		return nil
	}
	return &Client{http: &hc}
}

type endpointKey struct{}

// Endpoint returns the bounded logical operation at the transport boundary,
// including redirected requests (net/http preserves the original context).
func Endpoint(req *http.Request) string {
	s, _ := req.Context().Value(endpointKey{}).(string)
	return s
}
func (c *Client) event(ctx context.Context, id, outcome string) {
	if c.Observe != nil {
		c.Observe(ctx, outcome, 1)
	}
	if outcome != "enclosure_verified" {
		slog.DebugContext(ctx, "mobile catalogue diagnostic", "id", id, "outcome", outcome)
	}
}

func request(ctx context.Context, raw, endpoint string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(context.WithValue(ctx, endpointKey{}, endpoint), http.MethodGet, raw, nil)
	if err == nil {
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "com.radiofrance.radio.radiofrance.android/9.29-android (Android 14; samsung; SM-G991B)")
	}
	return req, err
}

type statusError int

func (s statusError) Error() string { return fmt.Sprintf("upstream HTTP %d", int(s)) }
func IsUnavailable(err error) bool {
	return unavailable(err)
}
func unavailable(err error) bool {
	return errors.Is(err, statusError(404)) || errors.Is(err, statusError(410))
}

type retryKey struct{}

func IsRetry(req *http.Request) bool {
	retry, _ := req.Context().Value(retryKey{}).(bool)
	return retry
}
func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if req.Context().Err() != nil {
		return resp, err
	}
	delay := 150 * time.Millisecond
	if err != nil {
		var network net.Error
		if !errors.As(err, &network) || !network.Timeout() {
			return nil, err
		}
	} else {
		switch resp.StatusCode {
		case 429, 502, 503, 504:
		default:
			return resp, nil
		}
		if retry := resp.Header.Get("Retry-After"); retry != "" {
			if n, e := strconv.Atoi(retry); e == nil && n >= 0 && n <= 1 {
				delay = time.Duration(n) * time.Second
			} else {
				return resp, nil
			}
		}
		resp.Body.Close()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-timer.C:
	}
	return c.http.Do(req.Clone(context.WithValue(req.Context(), retryKey{}, true)))
}
func (c *Client) get(ctx context.Context, endpoint, raw string, out any) error {
	req, err := request(ctx, raw, endpoint)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return statusError(resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON+1))
	if err != nil {
		return err
	}
	if len(body) > maxJSON {
		return errors.New("catalogue payload exceeds limit")
	}
	if err = json.Unmarshal(body, out); err != nil {
		c.event(ctx, endpoint, "parser_failure")
		return fmt.Errorf("%s JSON: %w", endpoint, err)
	}
	return nil
}
func validID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
func imageURL(id string) string {
	if !validID(id) {
		return ""
	}
	return apiBase + "/sapik/images/" + id + "/568x568"
}
func publicLink(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return raw
}

type action struct {
	Type, ID string
	Shimmer  struct{ ID string }
}
type block struct {
	Type   string
	Widget struct {
		Label, Content, Style string
		Action                action
	}
}
type appendLink struct {
	Path            string
	Params          map[string]string
	IsAuthenticated bool
}
type highlight struct {
	Format   string
	Items    []block
	Append   *appendLink
	Metadata struct{ Playlist json.RawMessage }
}
type layout struct {
	ID, Title, Type string
	Header          struct {
		Bottom        struct{ Titles struct{ Subtitle string } }
		Image         struct{ ID string }
		NavigationBar struct{ TrailingButtons []struct{ Action action } }
	}
	Highlights []highlight
}

func (c *Client) bad(ctx context.Context, id, msg string) error {
	c.event(ctx, id, "parser_failure")
	return errors.New(msg)
}
func editorial(l layout) string {
	var parts []string
	for _, h := range l.Highlights {
		for _, item := range h.Items {
			var s string
			switch item.Type {
			case "markdown":
				s = item.Widget.Content
			case "text":
				if strings.HasPrefix(item.Widget.Style, "paragraph") {
					s = item.Widget.Label
				}
			}
			if s = strings.TrimSpace(s); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

var ErrShowMissing = errors.New("show unavailable")

func (c *Client) Show(ctx context.Context, id string) (Show, error) {
	var show Show
	if !validID(id) {
		return show, errors.New("invalid show ID")
	}
	var concept, info layout
	if err := c.get(ctx, "information", sapik+"layout/"+id, &concept); err != nil {
		if unavailable(err) {
			return show, ErrShowMissing
		}
		return show, err
	}
	if err := c.get(ctx, "information", sapik+"layout/"+id+"/informations", &info); err != nil {
		return show, err
	}
	if concept.ID != id || strings.TrimSpace(concept.Title) == "" || info.ID != id || info.Highlights == nil {
		return show, c.bad(ctx, id, "invalid concept or informations layout")
	}
	show.Title = concept.Title
	show.ImageURL = imageURL(concept.Header.Image.ID)
	show.Description = editorial(info)
	for _, b := range concept.Header.NavigationBar.TrailingButtons {
		if b.Action.Type == "share" {
			show.Link = publicLink(b.Action.ID)
			break
		}
	}
	return show, nil
}

func (c *Client) Page(ctx context.Context, id, cursor string) (Page, error) {
	var page Page
	if !validID(id) {
		return page, errors.New("invalid show ID")
	}
	path := "layout/" + id + "/expressions"
	var sections []highlight
	if cursor == "" {
		var l layout
		if err := c.get(ctx, "list", sapik+path, &l); err != nil {
			return page, err
		}
		if l.ID != id {
			return page, c.bad(ctx, id, "episode list belongs to a different show")
		}
		sections = l.Highlights
	} else {
		u, err := url.ParseRequestURI("/" + cursor)
		if err != nil || u.Path != "/"+path+"/highlight" {
			return page, c.bad(ctx, id, "unexpected episode list continuation")
		}
		var h highlight
		if err := c.get(ctx, "list", sapik+cursor, &h); err != nil {
			return page, err
		}
		sections = []highlight{h}
	}
	seen := map[string]bool{}
	explicitEmpty := false
	for _, h := range sections {
		// Playlist metadata identifies the primary episode list on the initial
		// layout and excludes recommendations and cards linking back to a show.
		if cursor == "" && len(h.Metadata.Playlist) == 0 {
			continue
		}
		if h.Format == "list" && h.Items != nil && len(h.Items) == 0 && h.Append == nil && (cursor != "" || strings.HasPrefix(string(h.Metadata.Playlist), "{")) {
			explicitEmpty = true
		}
		for _, b := range h.Items {
			a := b.Widget.Action
			if a.Type != "openLayout" || a.Shimmer.ID != "expression" || !validID(a.ID) {
				return page, c.bad(ctx, id, "unexpected card in episode list")
			}
			if !seen[a.ID] {
				seen[a.ID] = true
				page.IDs = append(page.IDs, a.ID)
			}
		}
		if h.Append != nil {
			if h.Append.IsAuthenticated || h.Append.Path != path+"/highlight" || len(h.Append.Params) == 0 || page.Next != "" {
				return page, c.bad(ctx, id, "invalid episode list append")
			}
			q := url.Values{}
			for k, v := range h.Append.Params {
				q.Set(k, v)
			}
			page.Next = h.Append.Path + "?" + q.Encode()
			if page.Next == cursor {
				return page, c.bad(ctx, id, "episode list append cycle")
			}
		}
	}
	if len(page.IDs) == 0 && explicitEmpty && page.Next == "" {
		page.IDs = []string{}
		return page, nil
	}
	if len(page.IDs) == 0 {
		c.event(ctx, id, "empty_page")
		return page, errors.New("unexpected empty episode list")
	}
	return page, nil
}
