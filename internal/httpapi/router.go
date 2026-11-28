// Package httpapi is the HTTP layer: routing and request handlers.
package httpapi

import (
	"context"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobilefeed"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
	"net/http"
)

type ShowSearch interface {
	Search(context.Context, string) ([]mobileprovider.SearchResult, error)
}
type FeedReader interface {
	Feed(context.Context, string, int) (mobilefeed.Result, error)
}
type ShowRegistry interface {
	Record(context.Context, string, string)
}
type Server struct {
	Search        ShowSearch
	Feeds         FeedReader
	ShowRegistry  ShowRegistry
	PublicBaseURL string
	OnRSSBytes    func(context.Context, int)
	OnDelivery    func(context.Context, string)
}

// Instrumenter wraps a handler under a short, low-cardinality route name,
// e.g. to record metrics/logs (*observability.Observability). Declared
// here so this package doesn't need to import that directly.
type Instrumenter interface {
	Wrap(route string, h http.HandlerFunc) http.HandlerFunc
}

// Routes returns the app's HTTP handler, with every route wrapped by each
// of instrs in turn (first one outermost).
func (s *Server) Routes(instrs ...Instrumenter) http.Handler {
	mux := http.NewServeMux()
	register := func(pattern, route string, h handlerFunc) {
		handler := adapt(h)
		for i := len(instrs) - 1; i >= 0; i-- {
			handler = instrs[i].Wrap(route, handler)
		}
		mux.HandleFunc(pattern, handler)
	}
	register("GET /{$}", "home", s.handleHome)
	register("GET /robots.txt", "robots", s.handleRobots)
	register("GET /search/", "search", s.handleSearch)
	register("GET /rss/{showId}", "rss", s.handleRSS)
	return mux
}
