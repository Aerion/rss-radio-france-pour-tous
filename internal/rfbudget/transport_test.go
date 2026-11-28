package rfbudget

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"

	"testing"
	"time"
)

type counter struct {
	calls, refresh int
	kind           map[string]int
}

func (c *counter) ObserveAttempt(context.Context, string, string, int, time.Duration) { c.calls++ }
func (c *counter) ObserveAttemptKind(_ context.Context, kind string)                  { c.kind[kind]++ }
func (c *counter) ObserveRefresh(_ context.Context, _ string, n int, _ time.Duration) { c.refresh = n }

func TestGlobalBudgetClassifiesDeadlineBeforeDispatch(t *testing.T) {
	tr := New(nil, nil, 1, func(*http.Request) (string, string) { return "sapik", "show" })
	if !tr.global.Allow() {
		t.Fatal("initial token unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, "GET", "http://unused.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tr.RoundTrip(request); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("transport error=%v context=%v", err, ctx.Err())
	}
}

func TestDetachedRefreshReportsWireCallsOnceAfterCompletion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	obs := &counter{kind: map[string]int{}, refresh: -1}
	ctx, finish := Refresh(t.Context(), obs, "refresh")

	if obs.refresh != -1 {
		t.Fatal("refresh reported before background work finished")
	}
	req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), "GET", server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := New(http.DefaultTransport, obs, 1e8, func(*http.Request) (string, string) { return "sapik", "list" })
	res, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	finish()
	if obs.refresh != 1 || obs.calls != 1 {
		t.Fatalf("refresh=%d calls=%d", obs.refresh, obs.calls)
	}
}

func TestCooldownSharedBetweenShowsAndIsolatedByHost(t *testing.T) {
	for _, tc := range []struct {
		code  int
		after string
	}{{429, "30"}, {503, time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)}} {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.URL.Path == "/first" {
				w.Header().Set("Retry-After", tc.after)
				w.WriteHeader(tc.code)
			}
		}))
		tr := New(http.DefaultTransport, nil, 1e8, nil)
		fetch := func(raw string) error {
			req, _ := http.NewRequestWithContext(t.Context(), "GET", raw, nil)
			res, err := tr.RoundTrip(req)
			if res != nil {
				res.Body.Close()
			}
			return err
		}
		if err := fetch(srv.URL + "/first"); err != nil {
			t.Fatal(err)
		}
		if err := fetch(srv.URL + "/another"); !errors.Is(err, errCooldown) || calls != 1 {
			t.Fatal(err, calls)
		}
		other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		if err := fetch(other.URL); err != nil {
			t.Fatal(err)
		}
		other.Close()
		req, _ := http.NewRequest("GET", srv.URL, nil)
		tr.cooldownMu.Lock()
		tr.cooldown[req.URL.Host] = time.Now().Add(-time.Second)
		tr.cooldownMu.Unlock()
		if err := fetch(srv.URL + "/again"); err != nil || calls != 2 {
			t.Fatal(err, calls)
		}
		srv.Close()
	}
}
