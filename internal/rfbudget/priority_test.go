package rfbudget

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A search request can make progress while background feed refreshes are queued.
func TestSearchAdmissionDuringBackgroundRefresh(t *testing.T) {
	var calls atomic.Int32
	position := make(chan int32, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path == "/search" {
			position <- n
		}
	}))
	defer server.Close()
	tr := New(http.DefaultTransport, nil, 10, func(*http.Request) (string, string) { return "sapik", "list" })
	client := &http.Client{Transport: tr}
	run := func(ctx context.Context, path string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Error(err)
			return
		}
		res, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		res.Body.Close()
	}
	saved, finish := Refresh(t.Context(), nil, "refresh")
	defer finish()

	var jobs sync.WaitGroup
	for i := range 8 {
		jobs.Add(1)
		go func() {
			defer jobs.Done()
			if i%2 == 0 {
				run(saved, "/saved")
				return
			}
			run(t.Context(), "/enrich")
		}()
	}
	defer jobs.Wait()
	until := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	run(Interactive(t.Context()), "/search")
	select {
	case n := <-position:
		t.Logf("search dispatched at position %d", n)
		if n > 4 {
			t.Errorf("search waited for %d earlier calls", n-1)
		}
	default:
		t.Error("search was never dispatched")
	}
}
