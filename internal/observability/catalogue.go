package observability

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/rfbudget"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Catalogue instrumentation uses logical provider/endpoint names supplied by
// the transport. HTTP codes are grouped to bound series as upstreams change.
type catalogueMetrics struct {
	meter            metric.Meter
	attempts         metric.Int64Counter
	attemptKinds     metric.Int64Counter
	workloadAttempts metric.Int64Counter
	deliveries       metric.Int64Counter
	duration         metric.Float64Histogram
	refreshCalls     metric.Int64Histogram
	refreshDuration  metric.Float64Histogram
	events           metric.Int64Counter
	age              metric.Float64Histogram
	firstFeedReady   metric.Float64Histogram
	firstPlayable    metric.Float64Histogram
	recoveryInterval metric.Float64Histogram
	rssBytes         metric.Int64Counter
}

func newCatalogueMetrics(meter metric.Meter) (catalogueMetrics, error) {
	m := catalogueMetrics{meter: meter}
	var err error
	if m.attempts, err = meter.Int64Counter("upstream_attempts_total"); err != nil {
		return m, err
	}
	if m.workloadAttempts, err = meter.Int64Counter("upstream_work_attempts_total", metric.WithDescription("Dispatched API and CDN attempts by workload, including retries and redirects.")); err != nil {
		return m, err
	}
	if m.deliveries, err = meter.Int64Counter("catalogue_deliveries_total", metric.WithDescription("RSS polls by feed delivery outcome.")); err != nil {
		return m, err
	}
	if m.attemptKinds, err = meter.Int64Counter("upstream_special_attempts_total"); err != nil {
		return m, err
	}
	for _, kind := range []string{"rate_limited", "missing_audio_recheck"} {
		m.attemptKinds.Add(context.Background(), 0, metric.WithAttributes(attribute.String("kind", kind)))
	}
	if m.duration, err = meter.Float64Histogram("upstream_duration_seconds", metric.WithExplicitBucketBoundaries(secondsBuckets...)); err != nil {
		return m, err
	}
	if m.refreshCalls, err = meter.Int64Histogram("catalogue_refresh_calls", metric.WithExplicitBucketBoundaries(0, 1, 2, 4, 7, 10, 25, 50, 100, 200)); err != nil {
		return m, err
	}
	if m.refreshDuration, err = meter.Float64Histogram("catalogue_refresh_duration_seconds", metric.WithExplicitBucketBoundaries(.1, 1, 5, 15, 30, 60, 120, 300, 900, 3600)); err != nil {
		return m, err
	}
	if m.events, err = meter.Int64Counter("catalogue_events_total"); err != nil {
		return m, err
	}
	// Export zero values so cached polls and quiet periods have an upstream call count.
	for _, workload := range []string{"background", "interactive"} {
		m.workloadAttempts.Add(context.Background(), 0, metric.WithAttributes(attribute.String("workload", workload), attribute.String("resource", "api")))
	}
	for _, outcome := range []string{"cache_hit", "cache_miss", "stale", "episode_reused", "episode_fetched", "refresh_complete", "refresh_failed", "queue_full", "audio_still_missing", "missing_audio_recovered", "empty_preview", "editorial_skipped_unplayable", "metadata_skipped_still_missing"} {
		m.events.Add(context.Background(), 0, metric.WithAttributes(attribute.String("outcome", outcome)))
	}
	m.firstFeedReady, err = meter.Float64Histogram("catalogue_first_feed_ready_seconds", metric.WithDescription("Time from the first cold front-page request to publication, including admission delays and retries."), metric.WithExplicitBucketBoundaries(1, 5, 15, 30, 60, 120, 300, 900, 3600, 21600))
	if err != nil {
		return m, err
	}
	m.firstPlayable, err = meter.Float64Histogram("catalogue_first_playable_seconds", metric.WithDescription("Time from first subscription request to availability of a playable feed item."), metric.WithExplicitBucketBoundaries(.1, .5, 1, 5, 15, 30, 60, 120, 300, 900, 3600, 21600))
	if err != nil {
		return m, err
	}
	m.recoveryInterval, err = meter.Float64Histogram("catalogue_audio_recovery_interval_seconds", metric.WithDescription("Time between last observed missing audio on a released episode and its recovery."), metric.WithExplicitBucketBoundaries(60, 3600, 86400, 604800, 2592000))
	if err != nil {
		return m, err
	}
	m.rssBytes, err = meter.Int64Counter("rss_body_bytes_total", metric.WithDescription("Payload bytes written for successful RSS responses at the application."))
	if err != nil {
		return m, err
	}
	m.age, err = meter.Float64Histogram("catalogue_feed_age_seconds", metric.WithExplicitBucketBoundaries(1, 15, 60, 300, 900, 3600, 21600, 86400, 604800))
	return m, err
}

func (o *Observability) ObserveAttempt(ctx context.Context, provider, endpoint string, status int, elapsed time.Duration) {
	class := "transport_error"
	switch status / 100 {
	case 2:
		class = "2xx"
	case 3:
		class = "3xx"
	case 4:
		class = "4xx"
	case 5:
		class = "5xx"
	}
	if status == http.StatusTooManyRequests {
		o.ObserveAttemptKind(ctx, "rate_limited")
	}
	resource := "api"
	if provider == "cdn" {
		resource = "cdn"
	}
	o.catalogue.workloadAttempts.Add(ctx, 1, metric.WithAttributes(attribute.String("workload", rfbudget.Workload(ctx)), attribute.String("resource", resource)))
	p, e := attribute.String("provider", provider), attribute.String("endpoint", endpoint)
	o.catalogue.attempts.Add(ctx, 1, metric.WithAttributes(p, e, attribute.String("status", class)))
	o.catalogue.duration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(p, e))
}

func (o *Observability) ObserveDelivery(ctx context.Context, outcome string) {
	o.catalogue.deliveries.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func (o *Observability) ObserveAttemptKind(ctx context.Context, kind string) {
	o.catalogue.attemptKinds.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", kind)))
}

func (o *Observability) ObserveRefresh(ctx context.Context, mode string, calls int, elapsed time.Duration) {
	work := "local"
	if calls > 0 {
		work = "upstream"
	}
	attr := metric.WithAttributes(attribute.String("mode", mode), attribute.String("work", work))
	o.catalogue.refreshCalls.Record(ctx, int64(calls), attr)
	o.catalogue.refreshDuration.Record(ctx, elapsed.Seconds(), attr)
}

func (o *Observability) ObserveCatalogueEvent(ctx context.Context, outcome string, count int) {
	if count > 0 {
		o.catalogue.events.Add(ctx, int64(count), metric.WithAttributes(attribute.String("outcome", outcome)))
	}
}

func (o *Observability) ObserveFirstFeedReady(ctx context.Context, elapsed time.Duration) {
	o.catalogue.firstFeedReady.Record(ctx, max(0, elapsed.Seconds()))
}

func (o *Observability) ObserveFeedAge(ctx context.Context, age time.Duration) {
	o.catalogue.age.Record(ctx, max(0, age.Seconds()))
}

// ObservePendingAge samples at scrape time so a stopped worker with no
// completed jobs is still visible. The source includes in-flight jobs.
func (o *Observability) ObservePendingAge(age func() time.Duration) {
	_, err := o.catalogue.meter.Float64ObservableGauge("enrichment_oldest_pending_seconds",
		metric.WithFloat64Callback(func(_ context.Context, obs metric.Float64Observer) error {
			obs.Observe(age().Seconds())
			return nil
		}))
	if err != nil {
		slog.Error("registering enrichment age metric", "error", err)
	}
}

// ObserveMobileQueue samples both queue measurements under the engine's same lock.
func (o *Observability) ObserveMobileQueue(snapshot func() (int, time.Duration)) {
	depth, err := o.catalogue.meter.Int64ObservableGauge("catalogue_queue_depth")
	if err != nil {
		slog.Error("registering catalogue queue depth", "error", err)
		return
	}
	age, err := o.catalogue.meter.Float64ObservableGauge("catalogue_oldest_queued_seconds")
	if err == nil {
		_, err = o.catalogue.meter.RegisterCallback(func(ctx context.Context, obs metric.Observer) error {
			n, a := snapshot()
			obs.ObserveInt64(depth, int64(n))
			obs.ObserveFloat64(age, a.Seconds())
			return nil
		}, depth, age)
	}
	if err != nil {
		slog.Error("registering catalogue queue metrics", "error", err)
	}
}

func (o *Observability) ObserveAudioRecoveryInterval(ctx context.Context, d time.Duration) {
	o.catalogue.recoveryInterval.Record(ctx, max(0, d.Seconds()))
}

func (o *Observability) ObserveRSSBytes(ctx context.Context, bytes int) {
	o.catalogue.rssBytes.Add(ctx, int64(bytes))
}
func (o *Observability) ObserveFirstPlayable(ctx context.Context, d time.Duration) {
	o.catalogue.firstPlayable.Record(ctx, max(0, d.Seconds()))
}

func (o *Observability) ObserveOldestSubscription(age func(context.Context) (time.Duration, error)) {
	_, err := o.catalogue.meter.Float64ObservableGauge("catalogue_oldest_first_subscription_seconds", metric.WithFloat64Callback(func(ctx context.Context, obs metric.Float64Observer) error {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		d, err := age(ctx)
		if err == nil {
			obs.Observe(d.Seconds())
		}
		return err
	}))
	if err != nil {
		slog.Error("registering first subscription age", "error", err)
	}
}
