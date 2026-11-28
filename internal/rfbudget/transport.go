// Package rfbudget shares admission and transport accounting across RF clients.
package rfbudget

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

type Observer interface {
	ObserveAttempt(context.Context, string, string, int, time.Duration)
	ObserveAttemptKind(context.Context, string)
	ObserveRefresh(context.Context, string, int, time.Duration)
}
type key int

const (
	poll key = iota
	interactive
	missingAudioRecheck
)

// Interactive marks search requests, which are outside RSS poll cost.
func Interactive(ctx context.Context) context.Context {
	return context.WithValue(ctx, interactive, true)
}

// MissingAudioRecheck marks wire attempts to revisit an episode previously missing audio.
func MissingAudioRecheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, missingAudioRecheck, true)
}

// Workload identifies who initiated a dispatched request. Enrichment workers
// use the service lifecycle context, independently of the poll which queued them.
func Workload(ctx context.Context) string {
	if ctx.Value(interactive) == true {
		return "interactive"
	}
	return "background"
}

// Refresh counts dispatched calls across all worker turns for a single page.
type refresh struct{ calls atomic.Int64 }

func Refresh(ctx context.Context, obs interface {
	ObserveRefresh(context.Context, string, int, time.Duration)
}, mode string) (context.Context, func()) {
	r := new(refresh)
	start := time.Now()
	return context.WithValue(ctx, poll, r), func() {
		if obs != nil {
			obs.ObserveRefresh(ctx, mode, int(r.calls.Load()), time.Since(start))
		}
	}
}

type Transport struct {
	cooldownMu     sync.Mutex
	cooldown       map[string]time.Time
	IsRetry        func(*http.Request) bool
	base           http.RoundTripper
	observer       Observer
	classify       func(*http.Request) (string, string)
	global         *rate.Limiter
	slots          chan struct{}
	backgroundWait chan struct{}
}

func New(base http.RoundTripper, obs Observer, perSecond float64, classify func(*http.Request) (string, string)) *Transport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &Transport{
		cooldown: make(map[string]time.Time), base: base, observer: obs, classify: classify,
		global: rate.NewLimiter(rate.Limit(perSecond), 1),
		slots:  make(chan struct{}, 8), backgroundWait: make(chan struct{}, 1),
	}
}

type ownedBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *ownedBody) Close() error { err := b.ReadCloser.Close(); b.once.Do(b.release); return err }

// Allow at most one queued reservation from detached refreshes and enrichment.
// Keep the global wire rate and in-flight limit shared by every caller.
func (t *Transport) admit(ctx context.Context) error {
	if Workload(ctx) == "background" {
		select {
		case t.backgroundWait <- struct{}{}:
			defer func() { <-t.backgroundWait }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case t.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := t.global.Wait(ctx); err != nil {
		<-t.slots
		// A one-token reservation can fail before the context expires if
		// its next slot falls beyond the caller's deadline.
		if _, limited := ctx.Deadline(); limited && ctx.Err() == nil {
			return errors.Join(context.DeadlineExceeded, err)
		}
		return err
	}
	return nil
}

var errCooldown = errors.New("upstream temporarily paused by Retry-After")

func (t *Transport) paused(host string) bool {
	t.cooldownMu.Lock()
	defer t.cooldownMu.Unlock()
	return time.Now().Before(t.cooldown[host])
}

func (t *Transport) recordCooldown(host string, resp *http.Response) {
	if resp.StatusCode != 429 && resp.StatusCode != 503 {
		return
	}
	now := time.Now()
	raw := strings.TrimSpace(resp.Header.Get("Retry-After"))
	until, err := http.ParseTime(raw)
	if err != nil {
		if seconds, parseErr := strconv.ParseUint(raw, 10, 32); parseErr == nil {
			until = now.Add(time.Duration(seconds) * time.Second)
		} else if resp.StatusCode == 429 {
			until = now.Add(time.Second)
		} else {
			return
		}
	}
	if !until.After(now) {
		return
	}
	t.cooldownMu.Lock()
	defer t.cooldownMu.Unlock()
	if until.After(t.cooldown[host]) {
		t.cooldown[host] = until
	}
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	r, _ := ctx.Value(poll).(*refresh)
	host := req.URL.Host
	if t.paused(host) {
		return nil, errCooldown
	}
	if err := t.admit(ctx); err != nil {
		return nil, err
	}
	release := func() { <-t.slots }
	// A peer can receive a cooldown while this request waits for a rate token.
	if t.paused(host) {
		release()
		return nil, errCooldown
	}
	provider, endpoint := "sapik", "other"
	if t.classify != nil {
		provider, endpoint = t.classify(req)
	}
	if r != nil {
		r.calls.Add(1)
	}
	start := time.Now()
	response, err := t.base.RoundTrip(req)
	status := 0
	if response != nil {
		t.recordCooldown(host, response)
		status = response.StatusCode
	}
	if t.observer != nil {
		t.observer.ObserveAttempt(ctx, provider, endpoint, status, time.Since(start))
		if ctx.Value(missingAudioRecheck) == true {
			t.observer.ObserveAttemptKind(ctx, "missing_audio_recheck")
		}
		if t.IsRetry != nil && t.IsRetry(req) {
			t.observer.ObserveAttemptKind(ctx, "retry")
		}
		if req.Response != nil {
			t.observer.ObserveAttemptKind(ctx, "redirect")
		}

	}
	if err != nil || response == nil || response.Body == nil {
		release()
	} else {
		response.Body = &ownedBody{ReadCloser: response.Body, release: release}
	}
	return response, err
}
