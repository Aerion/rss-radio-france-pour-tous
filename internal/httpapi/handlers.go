package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobilefeed"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/rfbudget"
)

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, err := w.Write(homepageHTML)
	return err
}

func (s *Server) handleRobots(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, err := fmt.Fprint(w, "User-agent: *\nDisallow: /rss/\n")
	return err
}

// searchResultJSON is the shape expected by the homepage's client-side
// search UI (internal/httpapi/web/index.html).
type searchResultJSON struct {
	Title  string `json:"title"`
	ImgURL string `json:"imgUrl"`
	RSSURL string `json:"rssUrl"`
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query().Get("query")
	if query == "" {
		http.Error(w, "Missing query parameter", http.StatusBadRequest)
		return nil
	}

	results, err := s.Search.Search(rfbudget.Interactive(r.Context()), query)
	if err != nil {
		return err
	}

	out := make([]searchResultJSON, len(results))
	for i, res := range results {
		out[i] = searchResultJSON{
			Title:  res.Title,
			ImgURL: res.ImgURL,
			RSSURL: s.PublicBaseURL + "/rss/" + res.ShowID,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(out)
}

func (s *Server) handleRSS(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("showId")
	parsed, err := uuid.Parse(id)
	if err != nil || len(id) != 36 {
		http.NotFound(w, r)
		return nil
	}
	id = parsed.String()
	// Preserve subscriptions using the former Charline explose les faits show ID.
	if id == "4c3dc888-0b2a-11e3-9f7b-782bcb6744eb" {
		id = "2fbe0b06-c904-4865-97e9-362d2e12ee3a"
	}
	page := 0
	if raw := r.URL.Query().Get("page"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || n < 0 {
			http.Error(w, "Invalid page", 400)
			return nil
		}
		page = int(n)
	}
	result, err := s.Feeds.Feed(r.Context(), id, page)
	state := result.State
	if err != nil {
		state = "error"
		if errors.Is(err, mobileprovider.ErrShowMissing) {
			state = "missing_show"
		}
	}
	if s.OnDelivery != nil {
		s.OnDelivery(r.Context(), state)
	}
	if errors.Is(err, mobileprovider.ErrShowMissing) {
		http.NotFound(w, r)
		return nil
	}
	if errors.Is(err, mobilefeed.ErrBusy) {
		w.Header().Set("Retry-After", "60")
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "Feed is being prepared. Retry shortly.", 503)
		return nil
	}
	if err != nil {
		return err
	}
	if s.ShowRegistry != nil {
		s.ShowRegistry.Record(r.Context(), id, result.Title)
	}
	w.Header().Set("X-Feed-State", state)
	if state == "building" {
		slog.InfoContext(r.Context(), "serving feed preview", "show", id, "page", page)
		w.Header().Set("Cache-Control", "no-store")
	} else {
		tag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(result.Body)))
		w.Header().Set("ETag", tag)
		if matchesETag(r.Header.Values("If-None-Match"), tag) {
			w.WriteHeader(http.StatusNotModified)

			return nil
		}
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	n := 0
	if r.Method != http.MethodHead {
		n, err = io.WriteString(w, result.Body)
	}
	if s.OnRSSBytes != nil {
		s.OnRSSBytes(r.Context(), n)
	}
	return err
}

// Conditional GET and HEAD use weak comparison. Commas inside quoted opaque
// tags belong to the tag, including when several header lines were supplied.
func matchesETag(values []string, tag string) bool {
	for _, raw := range values {
		raw = strings.TrimSpace(raw)
		for raw != "" {
			raw = strings.TrimLeft(raw, " \t,")
			if raw == "*" {
				return true
			}
			raw = strings.TrimPrefix(raw, "W/")
			if len(raw) < 2 || raw[0] != '"' {
				break
			}
			end := strings.IndexByte(raw[1:], '"')
			if end < 0 {
				break
			}
			candidate := raw[:end+2]
			raw = strings.TrimSpace(raw[end+2:])
			if raw != "" && raw[0] != ',' {
				break
			}
			if candidate == tag {
				return true
			}
		}
	}
	return false
}
